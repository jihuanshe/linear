// Package graphql implements the shared Linear GraphQL transport, operation
// classification, bounded retries (queries only), OAuth token renewal
// and viewer probe, 307/308 POST redirect blocking, dual-context shutdown, and
// forward/reverse/resumable cursor pagination.
package graphql

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jihuanshe/linear/internal/auth"
	"github.com/jihuanshe/linear/internal/clierr"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/parser"
)

const (
	DefaultTimeout = 60 * time.Second
	maxQueryTries  = 3
	maxOAuthRenews = 3
)

// OpKind distinguishes query from mutation after resolving operationName.
type OpKind string

const (
	OpQuery    OpKind = "query"
	OpMutation OpKind = "mutation"
)

// VarDef summarizes a declared GraphQL operation variable.
type VarDef struct {
	Name     string
	TypeName string
	NonNull  bool
	IsList   bool
}

// ParsedOp holds the selected operation's classification and variable definitions.
type ParsedOp struct {
	Kind          OpKind
	OperationName string
	Variables     map[string]VarDef
	RootFields    []string
	opDef         *ast.OperationDefinition
	fragments     map[string]*ast.FragmentDefinition
}

// ClassifyDocument parses src with gqlparser/v2, selects the single executable
// operation (honoring operationName), and rejects subscriptions, syntax errors,
// ambiguous operations, missing operations, and duplicate operation names.
func ClassifyDocument(src, operationName string) (*ParsedOp, error) {
	if strings.TrimSpace(src) == "" {
		return nil, clierr.Validation("GraphQL document must not be empty.", "Provide a valid query or mutation document.")
	}
	doc, gErr := parser.ParseQuery(&ast.Source{Input: src})
	if gErr != nil {
		return nil, clierr.Validation(
			fmt.Sprintf("Invalid GraphQL document: %s", gErr.Error()),
			"Fix the GraphQL syntax error before retrying.",
		)
	}
	if len(doc.Operations) == 0 {
		return nil, clierr.Validation("GraphQL document contains no operation.", "Include a query or mutation definition.")
	}

	var selected *ast.OperationDefinition
	if operationName != "" {
		var matches []*ast.OperationDefinition
		for _, op := range doc.Operations {
			if op.Name == operationName {
				matches = append(matches, op)
			}
		}
		if len(matches) == 0 {
			return nil, clierr.Validation(
				fmt.Sprintf("Operation %q not found in GraphQL document.", operationName),
				"Check `--operation-name` against the document.",
			)
		}
		if len(matches) > 1 {
			return nil, clierr.Validation(
				fmt.Sprintf("Duplicate operation name %q in GraphQL document.", operationName),
				"Give each operation in the document a unique name.",
			)
		}
		selected = matches[0]
	} else {
		if len(doc.Operations) > 1 {
			return nil, clierr.Validation(
				"GraphQL document contains multiple operations; specify `--operation-name`.",
				"Pass `--operation-name <name>` to select a single operation.",
			)
		}
		selected = doc.Operations[0]
	}

	var kind OpKind
	switch selected.Operation {
	case ast.Query:
		kind = OpQuery
	case ast.Mutation:
		kind = OpMutation
	case ast.Subscription:
		return nil, clierr.Validation(
			"GraphQL subscriptions are not supported.",
			"Use a query or mutation operation instead.",
		)
	default:
		return nil, clierr.Validation(fmt.Sprintf("Unsupported GraphQL operation type %q.", selected.Operation), "")
	}

	vars := make(map[string]VarDef, len(selected.VariableDefinitions))
	for _, vd := range selected.VariableDefinitions {
		isList := vd.Type.Elem != nil
		typeName := vd.Type.NamedType
		if typeName == "" && vd.Type.Elem != nil {
			typeName = vd.Type.Elem.Name()
		}
		vars[vd.Variable] = VarDef{
			Name:     vd.Variable,
			TypeName: typeName,
			NonNull:  vd.Type.NonNull,
			IsList:   isList,
		}
	}
	var roots []string
	for _, sel := range selected.SelectionSet {
		if f, ok := sel.(*ast.Field); ok {
			roots = append(roots, f.Name)
		}
	}
	frags := make(map[string]*ast.FragmentDefinition, len(doc.Fragments))
	for _, frag := range doc.Fragments {
		frags[frag.Name] = frag
	}
	return &ParsedOp{
		Kind:          kind,
		OperationName: selected.Name,
		Variables:     vars,
		RootFields:    roots,
		opDef:         selected,
		fragments:     frags,
	}, nil
}

// Request represents one logical GraphQL execution.
type Request struct {
	Query         string
	Variables     map[string]any
	OperationName string
	Op            *ParsedOp // Optional pre-classified operation.
}

// GraphQLErrorItem mirrors a single entry in a GraphQL `errors` array.
type GraphQLErrorItem struct {
	Message    string         `json:"message"`
	Path       []any          `json:"path,omitempty"`
	Locations  []any          `json:"locations,omitempty"`
	Extensions map[string]any `json:"extensions,omitempty"`
}

// RawResponse represents a valid GraphQL HTTP JSON envelope returned by the server.
type RawResponse struct {
	StatusCode int
	RawBody    []byte
	Envelope   map[string]json.RawMessage
	HasData    bool
	DataNonNil bool
	Errors     []GraphQLErrorItem
}

// Client executes GraphQL operations with shared transport guarantees.
type Client struct {
	Endpoint    string
	Principal   *auth.Principal
	Timeout     time.Duration
	UserAgent   string
	DispatchCtx context.Context // Cancelled on SIGINT/SIGTERM to stop new dispatches.
	InflightCtx context.Context // Kept alive on SIGINT/SIGTERM so in-flight receipts complete.
	HTTPClient  *http.Client
}

func NewClient(endpoint string, principal *auth.Principal, timeout time.Duration, userAgent string, dispatchCtx, inflightCtx context.Context) *Client {
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	if dispatchCtx == nil {
		dispatchCtx = context.Background()
	}
	if inflightCtx == nil {
		inflightCtx = context.Background()
	}
	return &Client{
		Endpoint:    endpoint,
		Principal:   principal,
		Timeout:     timeout,
		UserAgent:   userAgent,
		DispatchCtx: dispatchCtx,
		InflightCtx: inflightCtx,
		HTTPClient: &http.Client{
			// Never auto-follow redirects on POST/GraphQL requests (blocks 307/308 mutation replay).
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

func (c *Client) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (c *Client) sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Do executes a logical GraphQL request, honoring caller deadlines, query-only
// retries, Retry-After, OAuth shared renewal + viewer probe, and redirect blocking.
func (c *Client) Do(callerCtx context.Context, req Request) (*RawResponse, error) {
	if callerCtx == nil {
		callerCtx = context.Background()
	}
	op := req.Op
	if op == nil {
		var err error
		op, err = ClassifyDocument(req.Query, req.OperationName)
		if err != nil {
			return nil, err
		}
	}
	if op.Kind == OpMutation && c.Principal.Source == auth.SourceSharedReadOnly {
		return nil, clierr.Auth("Shared read-only access cannot write to Linear.", "Run `linear auth login` with your own credentials.")
	}
	if err := c.checkDispatch(); err != nil {
		return nil, err
	}

	// Compute shared logical deadline `end`, honoring any shorter caller deadline.
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	end := time.Now().Add(timeout)
	if dl, ok := callerCtx.Deadline(); ok && dl.Before(end) {
		end = dl
	}

	budgetCtx, cancelBudget := context.WithDeadline(c.InflightCtx, end)
	defer cancelBudget()
	// Also propagate explicit caller cancellation (separate from SIGINT dispatchCtx).
	go func() {
		select {
		case <-callerCtx.Done():
			cancelBudget()
		case <-budgetCtx.Done():
		}
	}()

	authHeader, err := c.Principal.AuthorizationHeader(budgetCtx)
	if err != nil {
		return nil, c.wrapAuthOrCancel(err, clierr.EffectNone)
	}

	payloadObj := map[string]any{
		"query": req.Query,
	}
	if req.Variables != nil {
		payloadObj["variables"] = req.Variables
	}
	if req.OperationName != "" {
		payloadObj["operationName"] = req.OperationName
	}
	var payloadBuf bytes.Buffer
	enc := json.NewEncoder(&payloadBuf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payloadObj); err != nil {
		return nil, clierr.Wrap(clierr.InternalError, "Failed to encode GraphQL request.", "", err)
	}
	payload := bytes.TrimSuffix(payloadBuf.Bytes(), []byte("\n"))

	isQuery := op.Kind == OpQuery
	maxTries := 1
	if isQuery {
		maxTries = maxQueryTries
	}

	raw, err := c.doWithRetries(budgetCtx, end, payload, authHeader, isQuery, maxTries)
	if err == nil && isQuery && c.Principal.UserOAuth != nil && classifyTokenRejection(raw, true) == tokenRejectionRejected {
		if err := c.checkDispatch(); err != nil {
			return nil, err
		}
		fresh, refreshErr := c.Principal.UserOAuth.Token(budgetCtx, authHeader)
		if refreshErr != nil {
			return nil, c.wrapAuthOrCancel(refreshErr, clierr.EffectNone)
		}
		raw, err = c.doWithRetries(budgetCtx, end, payload, fresh, true, 1)
	}
	if err != nil {
		return raw, err
	}

	// Renew rejected client_credentials tokens up to 3 times,
	// sharing one exchange across concurrent requests and sharing `end`.
	for renewal := range maxOAuthRenews {
		if c.Principal.OAuth == nil || c.DispatchCtx.Err() != nil {
			break
		}
		rejection := classifyTokenRejection(raw, isQuery)
		if rejection == tokenRejectionNone {
			return raw, nil
		}
		wait := time.Duration(renewal) * time.Second
		if isQuery && wait >= time.Until(end) {
			break
		}
		if rejection == tokenRejectionMissingUser {
			confirmed, probeErr := c.confirmRejectedToken(callerCtx, budgetCtx, end, authHeader)
			if probeErr != nil {
				return nil, probeErr
			}
			if !confirmed {
				break
			}
		}
		if renewal > 0 {
			if wait >= time.Until(end) {
				break
			}
			waitCtx, cancelWait := mergeCancel(budgetCtx, c.DispatchCtx)
			sErr := c.sleep(waitCtx, wait)
			cancelWait()
			if sErr != nil {
				break
			}
		}
		if c.DispatchCtx.Err() != nil || (isQuery && time.Until(end) <= 0) {
			break
		}
		if !isQuery {
			// Never resend a mutation; trigger async renewal for later requests only.
			_ = c.Principal.OAuth.StartRenew(authHeader)
			break
		}
		newAuth, ok, rErr := c.Principal.OAuth.Renew(budgetCtx, authHeader)
		if rErr != nil {
			return nil, c.wrapAuthOrCancel(rErr, clierr.EffectNone)
		}
		if !ok {
			break
		}
		authHeader = newAuth
		raw, err = c.doWithRetries(budgetCtx, end, payload, authHeader, true, maxQueryTries)
		if err != nil {
			return nil, err
		}
	}
	if raw != nil && raw.Envelope == nil {
		effect := clierr.EffectNone
		if !isQuery && raw.StatusCode != http.StatusUnauthorized && raw.StatusCode != http.StatusForbidden && raw.StatusCode != http.StatusTooManyRequests {
			effect = clierr.EffectUnknown
		}
		return nil, httpStatusError(raw.StatusCode, raw.RawBody, effect)
	}
	return raw, nil
}

func (c *Client) checkDispatch() error {
	if c.DispatchCtx.Err() != nil {
		return clierr.Signal(SignalCodeFromContext(c.DispatchCtx), clierr.EffectNone)
	}
	return nil
}

func (c *Client) wrapAuthOrCancel(err error, effect clierr.Effect) error {
	if ce, ok := errors.AsType[*clierr.Error](err); ok {
		return ce.WithEffect(clierr.MergeEffect(ce.Effect, effect))
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return clierr.Wrap(clierr.TimeoutError, "Request exceeded deadline.", "", err).WithEffect(effect)
	}
	if c.DispatchCtx.Err() != nil {
		return clierr.Signal(SignalCodeFromContext(c.DispatchCtx), effect)
	}
	return clierr.Wrap(clierr.NetworkError, "Request failed.", "", err).WithEffect(effect)
}

func (c *Client) doWithRetries(
	budgetCtx context.Context,
	end time.Time,
	payload []byte,
	authHeader string,
	isQuery bool,
	maxTries int,
) (*RawResponse, error) {
	effectOnAmbiguous := clierr.EffectNone
	if !isQuery {
		effectOnAmbiguous = clierr.EffectUnknown
	}
	for attempt := range maxTries {
		if c.DispatchCtx.Err() != nil {
			return nil, clierr.Signal(SignalCodeFromContext(c.DispatchCtx), clierr.EffectNone)
		}
		if time.Until(end) <= 0 {
			return nil, clierr.New(clierr.TimeoutError, "Request deadline expired before dispatch.", "")
		}

		httpReq, err := http.NewRequestWithContext(budgetCtx, http.MethodPost, c.Endpoint, bytes.NewReader(payload))
		if err != nil {
			return nil, clierr.Wrap(clierr.ValidationError, "Invalid GraphQL endpoint URL.", "Check LINEAR_GRAPHQL_ENDPOINT.", err)
		}
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("Authorization", authHeader)
		if c.UserAgent != "" {
			httpReq.Header.Set("User-Agent", c.UserAgent)
		}

		resp, reqErr := c.httpClient().Do(httpReq)
		if reqErr != nil {
			if isQuery && attempt+1 < maxTries && !errors.Is(budgetCtx.Err(), context.DeadlineExceeded) && c.DispatchCtx.Err() == nil {
				wait := backoffDelay(attempt)
				if wait < time.Until(end) {
					waitCtx, cancelWait := mergeCancel(budgetCtx, c.DispatchCtx)
					sErr := c.sleep(waitCtx, wait)
					cancelWait()
					if sErr == nil {
						continue
					}
				}
			}
			if errors.Is(reqErr, context.DeadlineExceeded) || errors.Is(budgetCtx.Err(), context.DeadlineExceeded) {
				return nil, clierr.Wrap(
					clierr.TimeoutError,
					"GraphQL request timed out.",
					"Inspect remote state before retrying if a mutation was dispatched.",
					reqErr,
				).WithEffect(effectOnAmbiguous)
			}
			return nil, clierr.Network(
				"GraphQL request failed before receiving a complete response.",
				"Check network connectivity and inspect remote state before retrying any mutation.",
				reqErr,
			).WithEffect(effectOnAmbiguous)
		}

		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			if isQuery && attempt+1 < maxTries && !errors.Is(budgetCtx.Err(), context.DeadlineExceeded) && c.DispatchCtx.Err() == nil {
				wait := backoffDelay(attempt)
				if wait < time.Until(end) {
					waitCtx, cancelWait := mergeCancel(budgetCtx, c.DispatchCtx)
					sErr := c.sleep(waitCtx, wait)
					cancelWait()
					if sErr == nil {
						continue
					}
				}
			}
			if errors.Is(readErr, context.DeadlineExceeded) || errors.Is(budgetCtx.Err(), context.DeadlineExceeded) {
				return nil, clierr.Wrap(
					clierr.TimeoutError,
					"Timed out reading GraphQL response body.",
					"Inspect remote state before retrying if a mutation was dispatched.",
					readErr,
				).WithEffect(effectOnAmbiguous)
			}
			return nil, clierr.Network(
				"Connection lost while reading GraphQL response.",
				"Inspect remote state before retrying any mutation.",
				readErr,
			).WithEffect(effectOnAmbiguous)
		}

		// Explicitly refuse HTTP 3xx redirects so 307/308 never replay POST/mutation.
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			return nil, clierr.New(
				clierr.NetworkError,
				fmt.Sprintf("Refused HTTP %d redirect on GraphQL POST endpoint.", resp.StatusCode),
				"Use the direct GraphQL endpoint URL without redirects.",
			).WithEffect(clierr.EffectNone)
		}

		parsed, validEnvelope := parseGraphQLEnvelope(resp.StatusCode, body)

		if isQuery && attempt+1 < maxTries && shouldRetryQuery(resp.StatusCode, parsed, validEnvelope) {
			wait, hasRetryAfter := parseRetryAfter(resp.Header.Get("Retry-After"))
			if !hasRetryAfter {
				wait = backoffDelay(attempt)
			}
			// Never wait past the remaining logical request budget.
			if wait >= time.Until(end) {
				if validEnvelope {
					return parsed, nil
				}
				return nil, httpStatusError(resp.StatusCode, body, clierr.EffectNone)
			}
			waitCtx, cancelWait := mergeCancel(budgetCtx, c.DispatchCtx)
			sErr := c.sleep(waitCtx, wait)
			cancelWait()
			if sErr != nil {
				if c.DispatchCtx.Err() != nil {
					return nil, clierr.Signal(SignalCodeFromContext(c.DispatchCtx), clierr.EffectNone)
				}
				if validEnvelope {
					return parsed, nil
				}
				return nil, clierr.New(clierr.TimeoutError, "Request timed out during retry wait.", "")
			}
			continue
		}

		if validEnvelope {
			return parsed, nil
		}
		if resp.StatusCode == http.StatusUnauthorized && (c.Principal.OAuth != nil || c.Principal.UserOAuth != nil) {
			// Allow outer OAuth renewal loop to see non-JSON 401.
			return &RawResponse{StatusCode: resp.StatusCode, RawBody: body}, nil
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			// HTTP 429 indicates the request was rejected before execution.
			return nil, httpStatusError(resp.StatusCode, body, clierr.EffectNone)
		}
		if !isQuery {
			return nil, clierr.Wrap(
				clierr.NetworkError,
				fmt.Sprintf("Invalid GraphQL response envelope (HTTP %d).", resp.StatusCode),
				"Inspect remote state before retrying this mutation.",
				httpBodyDebugError(resp.StatusCode, body),
			).WithEffect(clierr.EffectUnknown)
		}
		return nil, httpStatusError(resp.StatusCode, body, clierr.EffectNone)
	}
	return nil, clierr.New(clierr.NetworkError, "GraphQL query exhausted retry attempts.", "")
}

func backoffDelay(attempt int) time.Duration {
	return time.Duration(100*(attempt+1)) * time.Millisecond
}

func parseGraphQLEnvelope(status int, body []byte) (*RawResponse, bool) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, false
	}
	var env map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &env); err != nil || env == nil {
		return nil, false
	}
	rawData, hasData := env["data"]
	rawErrors, hasErrors := env["errors"]
	if !hasData && !hasErrors {
		return nil, false
	}
	dataNonNil := hasData && !bytes.Equal(bytes.TrimSpace(rawData), []byte("null"))
	var errs []GraphQLErrorItem
	if hasErrors && !bytes.Equal(bytes.TrimSpace(rawErrors), []byte("null")) {
		if err := json.Unmarshal(rawErrors, &errs); err != nil {
			return nil, false
		}
	}
	return &RawResponse{
		StatusCode: status,
		RawBody:    trimmed,
		Envelope:   env,
		HasData:    hasData,
		DataNonNil: dataNonNil,
		Errors:     errs,
	}, true
}

func shouldRetryQuery(status int, resp *RawResponse, validEnvelope bool) bool {
	if validEnvelope {
		// Never discard partial data by retrying.
		if resp.DataNonNil {
			return false
		}
		if len(resp.Errors) > 0 {
			// Only retry when EVERY error is a rate-limit error (never mixed/auth/validation).
			for _, e := range resp.Errors {
				if !IsRateLimitItem(e) {
					return false
				}
			}
			return status == 200 || status == 400 || status == 429 || status == 502 || status == 503 || status == 504
		}
	}
	return status == 429 || status == 502 || status == 503 || status == 504
}

// IsRateLimitItem checks both structured Linear RATELIMITED extensions and
// search endpoint text-only rate-limit messages.
func IsRateLimitItem(e GraphQLErrorItem) bool {
	if e.Extensions != nil {
		if code, _ := e.Extensions["code"].(string); strings.EqualFold(code, "RATELIMITED") {
			return true
		}
		if typ, _ := e.Extensions["type"].(string); strings.EqualFold(typ, "ratelimited") {
			return true
		}
	}
	msg := strings.ToLower(e.Message)
	return strings.Contains(msg, "rate limit") || strings.Contains(msg, "ratelimit") || strings.Contains(msg, "too many requests")
}

// ClassifyErrors maps a GraphQL response's HTTP status and error list to the
// closed v2 error code taxonomy.
func ClassifyErrors(resp *RawResponse) clierr.Code {
	if resp.StatusCode == http.StatusUnauthorized {
		return clierr.AuthError
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		if len(resp.Errors) == 0 || allMatch(resp.Errors, IsRateLimitItem) {
			return clierr.RateLimited
		}
	}
	for _, e := range resp.Errors {
		code, _ := e.Extensions["code"].(string)
		typ, _ := e.Extensions["type"].(string)
		switch strings.ToUpper(code) {
		case "AUTHENTICATION_ERROR", "FORBIDDEN":
			return clierr.AuthError
		case "GRAPHQL_VALIDATION_FAILED", "GRAPHQL_PARSE_FAILED":
			return clierr.ValidationError
		}
		if strings.EqualFold(typ, "authentication error") || strings.EqualFold(typ, "forbidden") {
			return clierr.AuthError
		}
		if strings.HasPrefix(e.Message, "Entity not found:") {
			return clierr.NotFoundError
		}
		if IsRateLimitItem(e) {
			return clierr.RateLimited
		}
	}
	if resp.StatusCode >= 500 {
		return clierr.NetworkError
	}
	return clierr.GraphQLError
}

func allMatch(items []GraphQLErrorItem, fn func(GraphQLErrorItem) bool) bool {
	for _, item := range items {
		if !fn(item) {
			return false
		}
	}
	return true
}

func httpStatusError(status int, body []byte, effect clierr.Effect) *clierr.Error {
	cause := httpBodyDebugError(status, body)
	switch status {
	case 401, 403:
		return clierr.Wrap(clierr.AuthError, fmt.Sprintf("Authentication failed (HTTP %d).", status), "", cause).WithEffect(effect)
	case 429:
		return clierr.Wrap(clierr.RateLimited, "Rate limited by Linear API (HTTP 429).", "", cause).WithEffect(effect)
	default:
		return clierr.Wrap(clierr.NetworkError, fmt.Sprintf("Unexpected HTTP %d from Linear API.", status), "", cause).WithEffect(effect)
	}
}

func httpBodyDebugError(status int, body []byte) error {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 512 {
		trimmed = append(append([]byte(nil), trimmed[:512]...), "..."...)
	}
	if len(trimmed) == 0 {
		return fmt.Errorf("http_status=%d", status)
	}
	return fmt.Errorf("http_status=%d body=%s", status, trimmed)
}

// DebugError summarizes HTTP status and GraphQL errors (including extensions,
// path, and locations) for LINEAR_DEBUG=1 stderr output without altering stdout
// JSON envelopes.
func (r *RawResponse) DebugError() error {
	if r == nil {
		return nil
	}
	var parts []string
	if r.StatusCode != 0 {
		parts = append(parts, fmt.Sprintf("http_status=%d", r.StatusCode))
	}
	if len(r.Errors) > 0 {
		if b, err := json.Marshal(r.Errors); err == nil {
			parts = append(parts, fmt.Sprintf("errors=%s", b))
		}
	} else if len(r.RawBody) > 0 {
		trimmed := bytes.TrimSpace(r.RawBody)
		if len(trimmed) > 512 {
			trimmed = append(append([]byte(nil), trimmed[:512]...), "..."...)
		}
		parts = append(parts, fmt.Sprintf("body=%s", trimmed))
	}
	if len(parts) == 0 {
		return nil
	}
	return errors.New("graphql: " + strings.Join(parts, " "))
}

func parseRetryAfter(val string) (time.Duration, bool) {
	val = strings.TrimSpace(val)
	if val == "" {
		return 0, false
	}
	if secs, err := strconv.ParseFloat(val, 64); err == nil && secs >= 0 {
		return time.Duration(secs * float64(time.Second)), true
	}
	if t, err := http.ParseTime(val); err == nil {
		d := max(time.Until(t), 0)
		return d, true
	}
	return 0, false
}

type tokenRejection int

const (
	tokenRejectionNone tokenRejection = iota
	tokenRejectionRejected
	tokenRejectionMissingUser
)

func classifyTokenRejection(resp *RawResponse, isQuery bool) tokenRejection {
	if resp == nil {
		return tokenRejectionNone
	}
	if resp.StatusCode != 401 && (!isQuery || resp.StatusCode != 400) {
		return tokenRejectionNone
	}
	if resp.DataNonNil {
		return tokenRejectionNone
	}
	if resp.StatusCode == 401 {
		return tokenRejectionRejected
	}
	if len(resp.Errors) > 0 {
		for _, e := range resp.Errors {
			code, _ := e.Extensions["code"].(string)
			if code != "INPUT_ERROR" || e.Message != "Entity not found: User" {
				return tokenRejectionNone
			}
		}
		return tokenRejectionMissingUser
	}
	return tokenRejectionNone
}

var viewerProbePayload = []byte(`{"query":"query { viewer { id } }"}`)

func (c *Client) confirmRejectedToken(callerCtx, budgetCtx context.Context, end time.Time, authHeader string) (bool, error) {
	if c.DispatchCtx.Err() != nil || budgetCtx.Err() != nil || time.Until(end) <= 0 {
		return false, nil
	}
	probe, err := c.doWithRetries(budgetCtx, end, viewerProbePayload, authHeader, true, 1)
	if err != nil {
		if callerCtx.Err() != nil {
			return false, err
		}
		return false, nil
	}
	return classifyTokenRejection(probe, true) != tokenRejectionNone, nil
}

func mergeCancel(a, b context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(a)
	go func() {
		select {
		case <-b.Done():
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

type signalCodeKey struct{}

// WithSignalCode attaches an exit signal code (130 or 143) getter to a context.
func WithSignalCode(ctx context.Context, codeFn func() int) context.Context {
	return context.WithValue(ctx, signalCodeKey{}, codeFn)
}

func SignalCodeFromContext(ctx context.Context) int {
	if fn, ok := ctx.Value(signalCodeKey{}).(func() int); ok && fn != nil {
		if code := fn(); code != 0 {
			return code
		}
	}
	return 130
}

// DecodeData unmarshals resp.Envelope["data"] into dst.
func (r *RawResponse) DecodeData(dst any) error {
	raw, ok := r.Envelope["data"]
	if !ok {
		return errors.New("missing data field in GraphQL response")
	}
	return json.Unmarshal(raw, dst)
}
