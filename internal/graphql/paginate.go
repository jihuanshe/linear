package graphql

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jihuanshe/linear/internal/clierr"
	"github.com/vektah/gqlparser/v2/ast"
)

// PaginationMode specifies forward ($after) or reverse ($before) cursor pagination.
type PaginationMode struct {
	VarName      string // "after" or "before"
	HasMoreField string // "hasNextPage" or "hasPreviousPage"
	CursorField  string // "endCursor" or "startCursor"
}

// ValidatePagination checks that op is a query defining optional `$after: String`
// or `$before: String` (never non-null `String!`), and rejects documents that
// statically select multiple connections or pass the cursor variable to multiple fields.
func ValidatePagination(op *ParsedOp) (PaginationMode, error) {
	if op.Kind != OpQuery {
		return PaginationMode{}, clierr.Validation(
			"`--paginate` is only supported for GraphQL queries, not mutations.",
			"Remove `--paginate` when executing a mutation.",
		)
	}
	after, hasAfter := op.Variables["after"]
	before, hasBefore := op.Variables["before"]
	if hasAfter && hasBefore {
		return PaginationMode{}, clierr.Validation(
			"`--paginate` cannot auto-select when both `$after` and `$before` are declared.",
			"Declare only `$after: String` for forward pagination or `$before: String` for reverse pagination.",
		)
	}
	var mode PaginationMode
	switch {
	case hasAfter:
		if after.IsList || after.TypeName != "String" || after.NonNull {
			return PaginationMode{}, clierr.Validation(
				"`--paginate` requires an optional `$after: String` variable definition.",
				"Change `$after` to nullable `String`.",
			)
		}
		mode = PaginationMode{VarName: "after", HasMoreField: "hasNextPage", CursorField: "endCursor"}
	case hasBefore:
		if before.IsList || before.TypeName != "String" || before.NonNull {
			return PaginationMode{}, clierr.Validation(
				"`--paginate` requires an optional `$before: String` variable definition.",
				"Change `$before` to nullable `String`.",
			)
		}
		mode = PaginationMode{VarName: "before", HasMoreField: "hasPreviousPage", CursorField: "startCursor"}
	default:
		return PaginationMode{}, clierr.Validation(
			"`--paginate` requires an optional `$after: String` or `$before: String` variable.",
			"Declare `$after: String` (or `$before: String`) in your query.",
		)
	}
	if op.opDef != nil {
		if err := validateSinglePaginatedConnection(op.opDef, op.fragments, mode.VarName); err != nil {
			return PaginationMode{}, err
		}
	}
	return mode, nil
}

func validateSinglePaginatedConnection(opDef *ast.OperationDefinition, frags map[string]*ast.FragmentDefinition, varName string) error {
	varUses := countFieldsUsingVar(opDef.SelectionSet, frags, varName)
	if varUses > 1 {
		return clierr.Validation(
			fmt.Sprintf("Pagination variable `$%s` is used on %d fields; `--paginate` supports only one paginated connection per query.", varName, varUses),
			"Keep a single paginated connection in the query or run separate requests.",
		)
	}
	connPaths := collectASTConnectionPaths(opDef.SelectionSet, frags)
	if len(connPaths) > 1 {
		return clierr.Validation(
			fmt.Sprintf("Query selects multiple connections (%s); `--paginate` supports only one connection per query.", strings.Join(connPaths, ", ")),
			"Select a single connection per `--paginate` query.",
		)
	}
	return nil
}

func expandSelectionFields(set ast.SelectionSet, frags map[string]*ast.FragmentDefinition, visited map[string]bool) []*ast.Field {
	var out []*ast.Field
	for _, sel := range set {
		switch s := sel.(type) {
		case *ast.Field:
			out = append(out, s)
		case *ast.InlineFragment:
			out = append(out, expandSelectionFields(s.SelectionSet, frags, visited)...)
		case *ast.FragmentSpread:
			if visited[s.Name] {
				continue
			}
			frag := frags[s.Name]
			if frag == nil {
				continue
			}
			visited[s.Name] = true
			out = append(out, expandSelectionFields(frag.SelectionSet, frags, visited)...)
			delete(visited, s.Name)
		}
	}
	return out
}

func fieldResponseKey(f *ast.Field) string {
	if f.Alias != "" {
		return f.Alias
	}
	return f.Name
}

func valueUsesVar(v *ast.Value, varName string) bool {
	if v == nil {
		return false
	}
	if v.Kind == ast.Variable && v.Raw == varName {
		return true
	}
	for _, ch := range v.Children {
		if valueUsesVar(ch.Value, varName) {
			return true
		}
	}
	return false
}

func countFieldsUsingVar(set ast.SelectionSet, frags map[string]*ast.FragmentDefinition, varName string) int {
	count := 0
	var walk func(ast.SelectionSet, map[string]bool)
	walk = func(ss ast.SelectionSet, visited map[string]bool) {
		for _, sel := range ss {
			switch s := sel.(type) {
			case *ast.Field:
				for _, arg := range s.Arguments {
					if valueUsesVar(arg.Value, varName) {
						count++
						break
					}
				}
				if len(s.SelectionSet) > 0 {
					walk(s.SelectionSet, visited)
				}
			case *ast.InlineFragment:
				walk(s.SelectionSet, visited)
			case *ast.FragmentSpread:
				if visited[s.Name] {
					continue
				}
				frag := frags[s.Name]
				if frag == nil {
					continue
				}
				visited[s.Name] = true
				walk(frag.SelectionSet, visited)
				delete(visited, s.Name)
			}
		}
	}
	walk(set, map[string]bool{})
	return count
}

func collectASTConnectionPaths(set ast.SelectionSet, frags map[string]*ast.FragmentDefinition) []string {
	var paths []string
	var walk func(ast.SelectionSet, []string)
	walk = func(ss ast.SelectionSet, prefix []string) {
		fields := expandSelectionFields(ss, frags, map[string]bool{})
		for _, f := range fields {
			if len(f.SelectionSet) == 0 {
				continue
			}
			key := fieldResponseKey(f)
			cur := append(append([]string(nil), prefix...), key)
			children := expandSelectionFields(f.SelectionSet, frags, map[string]bool{})
			isConn := false
			for _, ch := range children {
				ck := fieldResponseKey(ch)
				if ck == "nodes" || ck == "pageInfo" {
					isConn = true
					break
				}
			}
			if isConn {
				p := strings.Join(cur, ".")
				if !slices.Contains(paths, p) {
					paths = append(paths, p)
				}
				continue
			}
			walk(f.SelectionSet, cur)
		}
	}
	walk(set, nil)
	return paths
}

// ExecutePaginated fetches all pages for a raw `linear api --paginate` query,
// preserving the first page's `extensions`, supporting initial `$after`/`$before`
// cursor resumption, concatenating `nodes` without flattening, and rejecting
// repeated cursors, empty cursors, malformed connections, or later-page errors.
func (c *Client) ExecutePaginated(ctx context.Context, req Request, mode PaginationMode) (map[string]any, *RawResponse, error) {
	baseVars := make(map[string]any, len(req.Variables)+1)
	maps.Copy(baseVars, req.Variables)
	var cursor any
	if initial, ok := baseVars[mode.VarName]; ok {
		if initial != nil {
			s, isStr := initial.(string)
			if !isStr || s == "" {
				return nil, nil, clierr.Validation(
					fmt.Sprintf("Initial `$%s` cursor must be a non-empty string or null.", mode.VarName),
					"",
				)
			}
			cursor = s
		}
	}
	seenCursors := map[string]struct{}{}
	if s, ok := cursor.(string); ok {
		seenCursors[s] = struct{}{}
	}

	var firstExtensions any
	hasFirstExtensions := false
	var connPath []string
	var mergedData map[string]any
	var pages [][]any
	var totalNodes int
	var mergedPageInfo map[string]any

	for page := 0; ; page++ {
		pageVars := make(map[string]any, len(baseVars)+1)
		maps.Copy(pageVars, baseVars)
		pageVars[mode.VarName] = cursor

		raw, err := c.Do(ctx, Request{
			Query:         req.Query,
			Variables:     pageVars,
			OperationName: req.OperationName,
			Op:            req.Op,
		})
		if err != nil {
			return nil, nil, err
		}
		if len(raw.Errors) > 0 {
			// Return raw GraphQL envelope so caller preserves partial data + errors and exits non-zero.
			return nil, raw, nil
		}
		doc, err := decodeObject(raw.RawBody)
		if err != nil {
			return nil, nil, clierr.Wrap(clierr.GraphQLError, "Invalid paginated JSON response.", "", err)
		}
		dataObj, ok := doc["data"].(map[string]any)
		if !ok || dataObj == nil {
			return nil, nil, clierr.Wrap(clierr.GraphQLError, "Paginated response is missing `data` object.", "", raw.DebugError())
		}
		if page == 0 {
			if ext, hasExt := doc["extensions"]; hasExt {
				firstExtensions = ext
				hasFirstExtensions = true
			}
			path, findErr := findSingleConnectionPath(dataObj)
			if findErr != nil {
				if ce := clierr.As(findErr); ce != nil && ce.Cause == nil {
					ce.Cause = raw.DebugError()
				}
				return nil, nil, findErr
			}
			connPath = path
			mergedData = dataObj
		}

		connObj, getErr := lookupConnection(dataObj, connPath)
		if getErr != nil {
			if ce := clierr.As(getErr); ce != nil && ce.Cause == nil {
				ce.Cause = raw.DebugError()
			}
			return nil, nil, getErr
		}
		nodesRaw, hasNodes := connObj["nodes"]
		if !hasNodes {
			return nil, nil, clierr.Wrap(clierr.GraphQLError, "Paginated connection is missing `nodes`.", "", raw.DebugError())
		}
		nodes, isArr := nodesRaw.([]any)
		if !isArr {
			return nil, nil, clierr.Wrap(clierr.GraphQLError, "Paginated connection `nodes` is not an array.", "", raw.DebugError())
		}
		pageInfoRaw, hasPI := connObj["pageInfo"]
		if !hasPI {
			return nil, nil, clierr.Wrap(clierr.GraphQLError, "Paginated connection is missing `pageInfo`.", "", raw.DebugError())
		}
		pageInfo, isPIObj := pageInfoRaw.(map[string]any)
		if !isPIObj || pageInfo == nil {
			return nil, nil, clierr.Wrap(clierr.GraphQLError, "Paginated connection `pageInfo` is not an object.", "", raw.DebugError())
		}
		hasMore, isBool := pageInfo[mode.HasMoreField].(bool)
		if !isBool {
			return nil, nil, clierr.Wrap(
				clierr.GraphQLError,
				fmt.Sprintf("Paginated connection `pageInfo.%s` must be a boolean.", mode.HasMoreField),
				"",
				raw.DebugError(),
			)
		}
		pages = append(pages, nodes)
		totalNodes += len(nodes)
		if page == 0 {
			mergedPageInfo = maps.Clone(pageInfo)
		} else if mode.VarName == "after" {
			// Forward (`after`): preserve first page's startCursor/hasPreviousPage;
			// update endCursor/hasNextPage from the latest page.
			if v, ok := pageInfo["hasNextPage"]; ok {
				mergedPageInfo["hasNextPage"] = v
			}
			if v, ok := pageInfo["endCursor"]; ok {
				if v != nil || mergedPageInfo["endCursor"] == nil {
					mergedPageInfo["endCursor"] = v
				}
			}
			if v, ok := pageInfo["startCursor"]; ok && mergedPageInfo["startCursor"] == nil && v != nil {
				mergedPageInfo["startCursor"] = v
			}
		} else {
			// Reverse (`before`): preserve first page's endCursor/hasNextPage;
			// update startCursor/hasPreviousPage from each earlier page.
			if v, ok := pageInfo["hasPreviousPage"]; ok {
				mergedPageInfo["hasPreviousPage"] = v
			}
			if v, ok := pageInfo["startCursor"]; ok {
				if v != nil || mergedPageInfo["startCursor"] == nil {
					mergedPageInfo["startCursor"] = v
				}
			}
			if v, ok := pageInfo["endCursor"]; ok && mergedPageInfo["endCursor"] == nil && v != nil {
				mergedPageInfo["endCursor"] = v
			}
		}

		if !hasMore {
			break
		}
		nextCursor, isStr := pageInfo[mode.CursorField].(string)
		if !isStr || nextCursor == "" {
			return nil, nil, clierr.Wrap(
				clierr.GraphQLError,
				fmt.Sprintf("Paginated response reported `%s: true` with an empty `%s`.", mode.HasMoreField, mode.CursorField),
				"",
				raw.DebugError(),
			)
		}
		if _, dup := seenCursors[nextCursor]; dup {
			return nil, nil, clierr.Wrap(
				clierr.GraphQLError,
				fmt.Sprintf("Pagination aborted: repeated cursor %q.", nextCursor),
				"",
				raw.DebugError(),
			)
		}
		seenCursors[nextCursor] = struct{}{}
		cursor = nextCursor
	}

	allNodes := make([]any, 0, totalNodes)
	if mode.VarName == "before" {
		for i := len(pages) - 1; i >= 0; i-- {
			allNodes = append(allNodes, pages[i]...)
		}
	} else {
		for _, p := range pages {
			allNodes = append(allNodes, p...)
		}
	}
	targetConn, _ := lookupConnection(mergedData, connPath)
	targetConn["nodes"] = allNodes
	targetConn["pageInfo"] = mergedPageInfo

	out := map[string]any{"data": mergedData}
	if hasFirstExtensions {
		out["extensions"] = firstExtensions
	}
	return out, nil, nil
}

// TruncatedConnections inspects a non-paginated GraphQL `data` payload and
// returns dotted paths of connections that report hasNextPage or hasPreviousPage.
func TruncatedConnections(rawBody []byte) []string {
	doc, err := decodeObject(rawBody)
	if err != nil {
		return nil
	}
	dataObj, ok := doc["data"].(map[string]any)
	if !ok {
		return nil
	}
	var out []string
	walkTruncated(dataObj, "", &out)
	return out
}

func walkTruncated(obj map[string]any, prefix string, out *[]string) {
	if pi, ok := obj["pageInfo"].(map[string]any); ok {
		if next, _ := pi["hasNextPage"].(bool); next {
			*out = append(*out, prefix)
		} else if prev, _ := pi["hasPreviousPage"].(bool); prev {
			*out = append(*out, prefix)
		}
	}
	for k, v := range obj {
		if k == "pageInfo" {
			continue
		}
		childPath := k
		if prefix != "" {
			childPath = prefix + "." + k
		}
		if child, ok := v.(map[string]any); ok {
			walkTruncated(child, childPath, out)
		}
	}
}

func findSingleConnectionPath(data map[string]any) ([]string, error) {
	var paths [][]string
	var walk func(obj map[string]any, cur []string)
	walk = func(obj map[string]any, cur []string) {
		_, hasNodes := obj["nodes"]
		_, hasPI := obj["pageInfo"]
		if len(cur) > 0 && (hasNodes || hasPI) {
			cp := append([]string(nil), cur...)
			paths = append(paths, cp)
			return
		}
		for k, v := range obj {
			if child, ok := v.(map[string]any); ok {
				walk(child, append(cur, k))
			}
		}
	}
	walk(data, nil)
	if len(paths) == 0 {
		return nil, clierr.New(clierr.GraphQLError, "Paginated response contains no `{nodes, pageInfo}` connection.", "")
	}
	if len(paths) > 1 {
		return nil, clierr.New(clierr.GraphQLError, "Paginated response contains multiple connections; select one connection per `--paginate` query.", "")
	}
	return paths[0], nil
}

func lookupConnection(data map[string]any, path []string) (map[string]any, error) {
	cur := data
	for _, seg := range path {
		next, ok := cur[seg].(map[string]any)
		if !ok || next == nil {
			return nil, clierr.New(clierr.GraphQLError, fmt.Sprintf("Missing connection object at %q.", seg), "")
		}
		cur = next
	}
	return cur, nil
}

func decodeObject(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	if m == nil {
		return nil, fmt.Errorf("expected JSON object")
	}
	return m, nil
}
