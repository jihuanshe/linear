package cli

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/jihuanshe/linear/internal/clierr"
	"github.com/jihuanshe/linear/internal/graphql"
	"github.com/jihuanshe/linear/internal/output"
	"github.com/jihuanshe/linear/internal/ui"
)

var projectURLRe = regexp.MustCompile(`(?i)^https?://linear\.app/([^/]+)/project/([^/?#]+)(?:[/?#].*)?$`)

// FavoriteCmd unifies v1's separate `issue favorite` and `project favorite`
// domains into 3 leaves (`list`, `add`, `remove`).
type FavoriteCmd struct {
	List   FavoriteListCmd   `cmd:"" aliases:"ls" help:"List favorites (includes createdAt)."`
	Add    FavoriteAddCmd    `cmd:"" help:"Add one or more issues/projects to favorites (idempotent)."`
	Remove FavoriteRemoveCmd `cmd:"" help:"Remove one or more issues/projects from favorites (idempotent)."`
}

func fetchAllFavorites(ctx context.Context, client *graphql.Client) ([]map[string]any, PageInfo, error) {
	return fetchAllPages(ctx, 0, true, 100, func(ctx context.Context, after *string, first int) (Connection[map[string]any], error) {
		raw, err := queryExec(ctx, client, `query FavoritesPage($first: Int, $after: String) {
  favorites(first: $first, after: $after) {
    nodes {
      id type folderName url sortOrder createdAt updatedAt
      parent { id folderName }
      issue { id identifier title url }
      project { id slugId name url }
    }
    pageInfo { hasNextPage hasPreviousPage startCursor endCursor }
  }
}`, map[string]any{"first": first, "after": after})
		if err != nil {
			return Connection[map[string]any]{}, err
		}
		var d struct {
			Favorites Connection[map[string]any] `json:"favorites"`
		}
		if err := raw.DecodeData(&d); err != nil {
			return Connection[map[string]any]{}, clierr.Wrap(clierr.GraphQLError, "Invalid favorites response.", "", err)
		}
		return d.Favorites, nil
	})
}

func validateFavoriteType(t string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(t))
	if v == "" || v == "issue" || v == "project" {
		return v, nil
	}
	return "", clierr.Validation(fmt.Sprintf("Invalid `--type` value %q.", t), "Use `issue` or `project`.")
}

type resolvedFavTarget struct {
	Kind  string // "issue" or "project"
	ID    string
	Label string
}

func resolveFavoriteTarget(ctx context.Context, client *graphql.Client, raw, explicitType string) (resolvedFavTarget, error) {
	ref := strings.TrimSpace(raw)
	if ref == "" {
		return resolvedFavTarget{}, clierr.Validation("Favorite target must not be empty.", "")
	}
	// Clear Linear URL or Issue identifier auto-detects type.
	if issueURLRe.MatchString(ref) || (explicitType == "" && issueIdentRe.MatchString(ref)) {
		if explicitType == "project" {
			return resolvedFavTarget{}, clierr.Validation(fmt.Sprintf("Target %q looks like an issue URL, conflicting with `--type project`.", ref), "")
		}
		s, err := fetchIssueSnapshot(ctx, client, ref)
		if err != nil {
			return resolvedFavTarget{}, err
		}
		return resolvedFavTarget{Kind: "issue", ID: s.Record.ID, Label: s.Record.Identifier}, nil
	}
	if m := projectURLRe.FindStringSubmatch(ref); m != nil {
		if explicitType == "issue" {
			return resolvedFavTarget{}, clierr.Validation(fmt.Sprintf("Target %q looks like a project URL, conflicting with `--type issue`.", ref), "")
		}
		slug, urlWS := parseProjectRef(ref)
		snap, err := fetchProjectSnapshot(ctx, client, ref, false, false)
		if err != nil {
			if urlWS != "" {
				return resolvedFavTarget{}, err
			}
			pid, pErr := resolveProjectID(ctx, client, slug)
			if pErr != nil {
				return resolvedFavTarget{}, pErr
			}
			return resolvedFavTarget{Kind: "project", ID: pid, Label: slug}, nil
		}
		return resolvedFavTarget{Kind: "project", ID: snap.ID, Label: slug}, nil
	}
	if explicitType == "issue" {
		s, err := fetchIssueSnapshot(ctx, client, ref)
		if err != nil {
			return resolvedFavTarget{}, err
		}
		return resolvedFavTarget{Kind: "issue", ID: s.Record.ID, Label: s.Record.Identifier}, nil
	}
	if explicitType == "project" {
		pid, err := resolveProjectID(ctx, client, ref)
		if err != nil {
			return resolvedFavTarget{}, err
		}
		return resolvedFavTarget{Kind: "project", ID: pid, Label: ref}, nil
	}
	// Bare UUID or name: try both issue and project; propagate non-NotFound errors.
	var matches []resolvedFavTarget
	if s, err := fetchIssueSnapshot(ctx, client, ref); err == nil {
		matches = append(matches, resolvedFavTarget{Kind: "issue", ID: s.Record.ID, Label: s.Record.Identifier})
	} else if clierr.As(err).Code != clierr.NotFoundError {
		return resolvedFavTarget{}, err
	}
	if pid, err := resolveProjectID(ctx, client, ref); err == nil {
		matches = append(matches, resolvedFavTarget{Kind: "project", ID: pid, Label: ref})
	} else if clierr.As(err).Code != clierr.NotFoundError {
		return resolvedFavTarget{}, err
	}
	if len(matches) == 0 {
		return resolvedFavTarget{}, clierr.NotFound(fmt.Sprintf("No issue or project matched %q.", ref), "Pass `--type issue` or `--type project` with an exact ID or identifier.")
	}
	if len(matches) > 1 {
		return resolvedFavTarget{}, clierr.New(
			clierr.AmbiguousError,
			fmt.Sprintf("Target %q matched both an issue and a project.", ref),
			"Disambiguate with `--type issue` or `--type project`.",
		)
	}
	return matches[0], nil
}

type FavoriteListCmd struct {
	Type string `name:"type" help:"Filter by favorite type: issue or project."`
}

func (c *FavoriteListCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, true, true); err != nil {
		return err
	}
	ft, err := validateFavoriteType(c.Type)
	if err != nil {
		return err
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	all, pi, err := fetchAllFavorites(rt.InflightCtx, client)
	if err != nil {
		return err
	}
	nodes := all
	if ft != "" {
		nodes = make([]map[string]any, 0, len(all))
		for _, n := range all {
			if strings.EqualFold(strField(n, "type"), ft) {
				nodes = append(nodes, n)
			}
		}
	}
	return emitList(rt, nodes, pi, nil,
		func(n map[string]any) string { return strField(n, "id") },
		func(st ui.Style, w io.Writer) {
			rows := make([][]string, 0, len(nodes))
			for _, n := range nodes {
				folder := nestedStr(n, "parent", "folderName")
				if folder == "" {
					folder = "-"
				}
				title := nestedStr(n, "issue", "title")
				if title == "" {
					title = nestedStr(n, "project", "name")
				}
				if title == "" {
					title = strField(n, "folderName")
				}
				rows = append(rows, []string{strField(n, "type"), folder, title, strField(n, "createdAt")})
			}
			st.RenderTable(w, []string{"TYPE", "FOLDER", "TITLE", "CREATED"}, rows, []int{10, 18, 60, 24})
		},
	)
}

type FavoriteAddCmd struct {
	Targets []string `arg:"" name:"target" help:"One or more issue/project IDs, identifiers, names, or URLs."`
	Type    string   `name:"type" help:"Disambiguate target type: issue or project."`
	Folder  string   `name:"folder" help:"Optional favorite folder name (created if missing)."`
}

func (c *FavoriteAddCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, true, true); err != nil {
		return err
	}
	ft, err := validateFavoriteType(c.Type)
	if err != nil {
		return err
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	existing, _, err := fetchAllFavorites(rt.InflightCtx, client)
	if err != nil {
		return err
	}
	var parentFolderID string
	var matchedFolders []string
	if hasFlag(rt.Args, "--folder") && strings.TrimSpace(c.Folder) == "" {
		return clierr.Validation("`--folder` cannot be empty.", "")
	}
	if c.Folder != "" {
		for _, n := range existing {
			if strField(n, "type") == "folder" && strings.EqualFold(strField(n, "folderName"), c.Folder) {
				matchedFolders = append(matchedFolders, strField(n, "id"))
			}
		}
		if len(matchedFolders) > 1 {
			return clierr.New(clierr.AmbiguousError, fmt.Sprintf("Multiple favorite folders matched %q.", c.Folder), "Rename duplicate folders in Linear or omit `--folder`.")
		}
		if len(matchedFolders) == 1 {
			parentFolderID = matchedFolders[0]
		}
	}

	ensureFolder := func() (string, bool, error) {
		if c.Folder == "" || parentFolderID != "" {
			return parentFolderID, false, nil
		}
		raw, err := client.Do(rt.InflightCtx, graphql.Request{
			Query:     `mutation CreateFavFolder($input: FavoriteCreateInput!) { favoriteCreate(input: $input) { success favorite { id folderName } } }`,
			Variables: map[string]any{"input": map[string]any{"folderName": c.Folder}},
		})
		if err != nil {
			ce := clierr.As(err)
			rt.recordEffect(ce.Effect)
			return "", false, ce
		}
		if len(raw.Errors) > 0 && !raw.DataNonNil {
			return "", false, mutationErrorWithoutData(rt, raw)
		}
		var fd struct {
			FavoriteCreate *struct {
				Success  bool           `json:"success"`
				Favorite map[string]any `json:"favorite"`
			} `json:"favoriteCreate"`
		}
		if len(raw.Errors) > 0 || raw.DecodeData(&fd) != nil || fd.FavoriteCreate == nil || !fd.FavoriteCreate.Success || strField(fd.FavoriteCreate.Favorite, "id") == "" {
			rt.recordEffect(clierr.EffectUnknown)
			return "", false, clierr.New(clierr.GraphQLError, "Failed to confirm favorite folder creation.", "").WithEffect(clierr.EffectUnknown)
		}
		parentFolderID = strField(fd.FavoriteCreate.Favorite, "id")
		existing = append(existing, map[string]any{"id": parentFolderID, "type": "folder", "folderName": c.Folder})
		rt.recordEffect(clierr.EffectApplied)
		return parentFolderID, true, nil
	}

	doOne := func(rawTarget string) (map[string]any, clierr.Effect, error) {
		target, err := resolveFavoriteTarget(rt.InflightCtx, client, rawTarget, ft)
		if err != nil {
			return nil, clierr.EffectNone, err
		}
		for _, n := range existing {
			matched := (target.Kind == "issue" && strings.EqualFold(nestedStr(n, "issue", "id"), target.ID)) ||
				(target.Kind == "project" && strings.EqualFold(nestedStr(n, "project", "id"), target.ID))
			if !matched {
				continue
			}
			if c.Folder != "" {
				curFolder := nestedStr(n, "parent", "folderName")
				if !strings.EqualFold(curFolder, c.Folder) {
					return nil, clierr.EffectNone, clierr.Conflict(
						fmt.Sprintf("Target %q is already favorited in folder %q, not %q.", target.Label, curFolder, c.Folder),
						"Remove the existing favorite first if you want to move it to another folder.",
					)
				}
			}
			return n, clierr.EffectNone, nil
		}
		folderID, createdFolder, err := ensureFolder()
		if err != nil {
			return nil, clierr.As(err).Effect, err
		}
		itemBaseEff := clierr.EffectNone
		if createdFolder {
			itemBaseEff = clierr.EffectApplied
		}
		inp := map[string]any{}
		if target.Kind == "issue" {
			inp["issueId"] = target.ID
		} else {
			inp["projectId"] = target.ID
		}
		if folderID != "" {
			inp["parentId"] = folderID
		}
		raw, err := client.Do(rt.InflightCtx, graphql.Request{
			Query:     `mutation AddFavorite($input: FavoriteCreateInput!) { favoriteCreate(input: $input) { success favorite { id type url createdAt issue { id identifier } project { id slugId name } parent { id folderName } } } }`,
			Variables: map[string]any{"input": inp},
		})
		if err != nil {
			ce := clierr.As(err)
			merged := clierr.MergeEffect(ce.Effect, itemBaseEff)
			return nil, merged, ce.WithEffect(merged)
		}
		if len(raw.Errors) > 0 && !raw.DataNonNil {
			mErr := mutationErrorWithoutData(rt, raw)
			ce := clierr.As(mErr)
			merged := clierr.MergeEffect(ce.Effect, itemBaseEff)
			return nil, merged, ce.WithEffect(merged)
		}
		var md struct {
			FavoriteCreate *struct {
				Success  bool           `json:"success"`
				Favorite map[string]any `json:"favorite"`
			} `json:"favoriteCreate"`
		}
		if len(raw.Errors) > 0 || raw.DecodeData(&md) != nil || md.FavoriteCreate == nil || !md.FavoriteCreate.Success {
			merged := clierr.MergeEffect(clierr.EffectUnknown, itemBaseEff)
			return nil, merged, clierr.New(clierr.GraphQLError, "Favorite creation was not confirmed.", "").WithEffect(merged)
		}
		existing = append(existing, md.FavoriteCreate.Favorite)
		return md.FavoriteCreate.Favorite, clierr.EffectApplied, nil
	}

	return runFavoriteTargets(rt, c.Targets, "Added favorite", doOne)
}

type FavoriteRemoveCmd struct {
	Targets []string `arg:"" name:"target" help:"One or more issue/project IDs, identifiers, names, or URLs."`
	Type    string   `name:"type" help:"Disambiguate target type: issue or project."`
}

func (c *FavoriteRemoveCmd) Run(rt *Runtime) error {
	if err := requireSupportedOutput(rt, true, true, true); err != nil {
		return err
	}
	ft, err := validateFavoriteType(c.Type)
	if err != nil {
		return err
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	existing, _, err := fetchAllFavorites(rt.InflightCtx, client)
	if err != nil {
		return err
	}

	doOne := func(rawTarget string) (map[string]any, clierr.Effect, error) {
		target, err := resolveFavoriteTarget(rt.InflightCtx, client, rawTarget, ft)
		if err != nil {
			return nil, clierr.EffectNone, err
		}
		matchIdx := -1
		for i, n := range existing {
			if target.Kind == "issue" && nestedStr(n, "issue", "id") == target.ID {
				matchIdx = i
				break
			}
			if target.Kind == "project" && nestedStr(n, "project", "id") == target.ID {
				matchIdx = i
				break
			}
		}
		if matchIdx < 0 {
			return map[string]any{"removed": false, "target": target.ID, "type": target.Kind}, clierr.EffectNone, nil
		}
		favID := strField(existing[matchIdx], "id")
		raw, err := client.Do(rt.InflightCtx, graphql.Request{
			Query:     `mutation RemoveFavorite($id: String!) { favoriteDelete(id: $id) { success entityId } }`,
			Variables: map[string]any{"id": favID},
		})
		if err != nil {
			ce := clierr.As(err)
			return nil, ce.Effect, ce
		}
		if len(raw.Errors) > 0 && !raw.DataNonNil {
			mErr := mutationErrorWithoutData(rt, raw)
			return nil, clierr.As(mErr).Effect, mErr
		}
		var md struct {
			FavoriteDelete *struct {
				Success bool `json:"success"`
			} `json:"favoriteDelete"`
		}
		if err := raw.DecodeData(&md); err != nil || md.FavoriteDelete == nil || !md.FavoriteDelete.Success {
			return nil, clierr.EffectUnknown, clierr.New(clierr.GraphQLError, "Favorite removal was not confirmed.", "").WithEffect(clierr.EffectUnknown)
		}
		existing = append(existing[:matchIdx], existing[matchIdx+1:]...)
		return map[string]any{"id": favID, "removed": true, "target": target.ID, "type": target.Kind}, clierr.EffectApplied, nil
	}

	return runFavoriteTargets(rt, c.Targets, "Removed favorite", doOne)
}

func runFavoriteTargets(rt *Runtime, targets []string, verb string, doOne func(string) (map[string]any, clierr.Effect, error)) error {
	if len(targets) == 1 && !rt.Root.JSONL {
		data, eff, err := doOne(targets[0])
		rt.recordEffect(eff)
		if err != nil {
			return err
		}
		if rt.Root.JSON {
			return output.EmitJSON(rt.Stdout, map[string]any{"ok": true, "effect": eff, "data": data}, rt.outputOptions(false))
		}
		if !rt.Root.Quiet {
			_, _ = fmt.Fprintf(rt.Stdout, "%s: %s (%s)\n", verb, targets[0], eff)
		}
		return nil
	}
	machine := rt.Root.JSON || rt.Root.JSONL
	var anyOK, anyFail bool
	var firstErr *clierr.Error
	for i, t := range targets {
		if rt.DispatchCtx.Err() != nil {
			for _, rem := range targets[i:] {
				if machine {
					_ = emitBatchLine(rt.Stdout, batchReceipt{ID: rem, Status: "unattempted", Effect: clierr.EffectNone})
				}
			}
			break
		}
		data, eff, err := doOne(t)
		rt.recordEffect(eff)
		if err != nil {
			ce := clierr.As(err)
			ce.Effect = clierr.MergeEffect(ce.Effect, eff)
			if firstErr == nil {
				firstErr = ce
			}
			ep := ce.Envelope().Error
			if ce.Effect == clierr.EffectUnknown {
				if machine {
					_ = emitBatchLine(rt.Stdout, batchReceipt{ID: t, Status: "unknown", Effect: clierr.EffectUnknown, Error: &ep})
					for _, rem := range targets[i+1:] {
						_ = emitBatchLine(rt.Stdout, batchReceipt{ID: rem, Status: "unattempted", Effect: clierr.EffectNone})
					}
				}
				return &rawExitError{code: 7}
			}
			anyFail = true
			if machine {
				_ = emitBatchLine(rt.Stdout, batchReceipt{ID: t, Status: "failed", Effect: ce.Effect, Error: &ep})
			} else {
				_, _ = fmt.Fprintf(rt.Stderr, "%s: failed (%s)\n", t, ce.Message)
			}
			continue
		}
		anyOK = true
		if machine {
			if wErr := emitBatchLine(rt.Stdout, batchReceipt{ID: t, Status: "completed", Effect: eff, Data: data}); wErr != nil {
				return wErr
			}
		} else if !rt.Root.Quiet {
			_, _ = fmt.Fprintf(rt.Stdout, "%s: %s (%s)\n", verb, t, eff)
		}
	}
	if anyFail {
		if anyOK || rt.effect == clierr.EffectApplied {
			return &rawExitError{code: 8}
		}
		if machine {
			return &rawExitError{code: firstErr.ExitCode()}
		}
		return firstErr
	}
	return nil
}
