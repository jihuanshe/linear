package cli

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/jihuanshe/linear/internal/clierr"
	"github.com/jihuanshe/linear/internal/graphql"
	"github.com/jihuanshe/linear/internal/ui"
)

var projectURLRe = regexp.MustCompile(`(?i)^https?://linear\.app/([^/]+)/project/([^/?#]+)(?:[/?#].*)?$`)

// FavoriteCmd exposes one favorite domain for issues and projects.
type FavoriteCmd struct {
	List   FavoriteListCmd   `cmd:"" outputs:"text,json,jsonl,quiet" help:"List favorites (includes createdAt)."`
	Add    FavoriteAddCmd    `cmd:"" outputs:"text,json,jsonl,quiet" writes:"true" help:"Add one or more issues/projects to favorites (idempotent)."`
	Remove FavoriteRemoveCmd `cmd:"" outputs:"text,json,jsonl,quiet" writes:"true" help:"Remove one or more issues/projects from favorites (idempotent)."`
}

// favoriteRow is the typed view of a favorite node (see teamRow).
type favoriteRow struct {
	ID         string `json:"id"`
	Type       string `json:"type"`
	FolderName string `json:"folderName"`
	CreatedAt  string `json:"createdAt"`
	Parent     struct {
		ID         string `json:"id"`
		FolderName string `json:"folderName"`
	} `json:"parent"`
	Issue struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	} `json:"issue"`
	Project struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"project"`
}

const favoritesPageQuery = `query FavoritesPage($first: Int, $after: String) {
  organization { id name urlKey }
  favorites(first: $first, after: $after) {
    nodes {
      id type folderName url sortOrder createdAt updatedAt
      parent { id folderName }
      issue { id identifier title url }
      project { id slugId name url }
    }
    pageInfo { hasNextPage hasPreviousPage startCursor endCursor }
  }
}`

func fetchFavorites(
	ctx context.Context,
	client *graphql.Client,
	limit int,
	fetchAll bool,
	defaultPage int,
	filterType string,
) ([]passNode[favoriteRow], PageInfo, orgMeta, error) {
	var org orgMeta
	if err := client.Principal.RequirePersonalContext(); err != nil {
		return nil, PageInfo{}, org, err
	}
	nodes, pi, err := fetchAllPages(ctx, limit, fetchAll, defaultPage, func(ctx context.Context, after *string, first int) (Connection[passNode[favoriteRow]], error) {
		reqFirst := first
		if filterType != "" && reqFirst < defaultPage {
			reqFirst = defaultPage
		}
		raw, err := queryExec(ctx, client, favoritesPageQuery, map[string]any{"first": reqFirst, "after": after})
		if err != nil {
			return Connection[passNode[favoriteRow]]{}, err
		}
		var d struct {
			Organization orgMeta                           `json:"organization"`
			Favorites    Connection[passNode[favoriteRow]] `json:"favorites"`
		}
		if err := raw.DecodeData(&d); err != nil {
			return Connection[passNode[favoriteRow]]{}, clierr.Wrap(clierr.GraphQLError, "Invalid favorites response.", "", err)
		}
		org = d.Organization
		if filterType != "" {
			filtered := make([]passNode[favoriteRow], 0, len(d.Favorites.Nodes))
			for _, n := range d.Favorites.Nodes {
				if strings.EqualFold(n.View.Type, filterType) {
					filtered = append(filtered, n)
				}
			}
			d.Favorites.Nodes = filtered
		}
		return d.Favorites, nil
	})
	return nodes, pi, org, err
}

func fetchAllFavorites(ctx context.Context, client *graphql.Client) ([]passNode[favoriteRow], PageInfo, error) {
	nodes, pi, _, err := fetchFavorites(ctx, client, 0, true, 100, "")
	return nodes, pi, err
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

func (t resolvedFavTarget) matches(f favoriteRow) bool {
	return (t.Kind == "issue" && strings.EqualFold(f.Issue.ID, t.ID)) ||
		(t.Kind == "project" && strings.EqualFold(f.Project.ID, t.ID))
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
	Type  string `name:"type" help:"Filter by favorite type: issue or project."`
	Limit int    `name:"limit" default:"50" help:"Maximum favorites to return."`
	All   bool   `name:"all" help:"Fetch all pages."`
}

func (c *FavoriteListCmd) Run(rt *Runtime) error {
	ft, err := validateFavoriteType(c.Type)
	if err != nil {
		return err
	}
	limit, fetchAll, err := parseLimitArgs(c.Limit, rt.flagSet("limit"), c.All)
	if err != nil {
		return err
	}
	client, err := rt.graphqlClient()
	if err != nil {
		return err
	}
	nodes, pi, org, err := fetchFavorites(rt.InflightCtx, client, limit, fetchAll, 50, ft)
	if err != nil {
		return err
	}
	return emitList(rt, nodes, pi, &listMeta{Organization: org},
		func(n passNode[favoriteRow]) string { return n.View.ID },
		func(st ui.Style, w io.Writer) {
			rows := make([][]string, 0, len(nodes))
			for _, node := range nodes {
				n := &node.View
				folder := n.Parent.FolderName
				if folder == "" {
					folder = "-"
				}
				title := n.Issue.Title
				if title == "" {
					title = n.Project.Name
				}
				if title == "" {
					title = n.FolderName
				}
				rows = append(rows, st.SanitizeRow(n.Type, folder, title, n.CreatedAt))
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
	if err := validateBatchWriteFlags(rt, len(c.Targets) > 1); err != nil {
		return err
	}
	if rt.flagSet("folder") && strings.TrimSpace(c.Folder) == "" {
		return clierr.Validation("`--folder` cannot be empty.", "")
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
	if c.Folder != "" {
		for _, n := range existing {
			if n.View.Type == "folder" && strings.EqualFold(n.View.FolderName, c.Folder) {
				matchedFolders = append(matchedFolders, n.View.ID)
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
		var fd struct {
			Favorite passNode[favoriteRow] `json:"favorite"`
		}
		if err := mutate(rt, client, `mutation CreateFavFolder($input: FavoriteCreateInput!) { favoriteCreate(input: $input) { success favorite { id folderName } } }`,
			map[string]any{"input": map[string]any{"folderName": c.Folder}}, "favoriteCreate", "Favorite folder creation", &fd); err != nil {
			if clierr.As(err).Effect == clierr.EffectApplied {
				// The folder exists but its ID is unconfirmed: stop before
				// a later target creates a second one.
				return "", false, stopBatch{err}
			}
			return "", false, err
		}
		if fd.Favorite.View.ID == "" || !strings.EqualFold(fd.Favorite.View.FolderName, c.Folder) {
			return "", false, stopBatch{receiptMismatch("Favorite folder creation")}
		}
		parentFolderID = fd.Favorite.View.ID
		return parentFolderID, true, nil
	}

	doOne := func(rawTarget string) (any, clierr.Effect, error) {
		target, err := resolveFavoriteTarget(rt.InflightCtx, client, rawTarget, ft)
		if err != nil {
			return nil, clierr.EffectNone, err
		}
		for _, n := range existing {
			if !target.matches(n.View) {
				continue
			}
			if c.Folder != "" {
				curFolder := n.View.Parent.FolderName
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
		var md struct {
			Favorite passNode[favoriteRow] `json:"favorite"`
		}
		if err := mutate(rt, client, `mutation AddFavorite($input: FavoriteCreateInput!) { favoriteCreate(input: $input) { success favorite { id type url createdAt issue { id identifier } project { id slugId name } parent { id folderName } } } }`,
			map[string]any{"input": inp}, "favoriteCreate", "Favorite creation", &md); err != nil {
			ce := clierr.As(err)
			merged := clierr.MergeEffect(ce.Effect, itemBaseEff)
			return nil, merged, ce.WithEffect(merged)
		}
		if f := md.Favorite.View; f.ID == "" || !target.matches(f) || (folderID != "" && !strings.EqualFold(f.Parent.ID, folderID)) {
			return nil, clierr.EffectApplied, receiptMismatch("Favorite creation")
		}
		existing = append(existing, md.Favorite)
		return md.Favorite, clierr.EffectApplied, nil
	}

	return runFavoriteTargets(rt, c.Targets, "Added favorite", doOne)
}

type FavoriteRemoveCmd struct {
	Targets []string `arg:"" name:"target" help:"One or more issue/project IDs, identifiers, names, or URLs."`
	Type    string   `name:"type" help:"Disambiguate target type: issue or project."`
}

func (c *FavoriteRemoveCmd) Run(rt *Runtime) error {
	if err := validateBatchWriteFlags(rt, len(c.Targets) > 1); err != nil {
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

	doOne := func(rawTarget string) (any, clierr.Effect, error) {
		target, err := resolveFavoriteTarget(rt.InflightCtx, client, rawTarget, ft)
		if err != nil {
			return nil, clierr.EffectNone, err
		}
		matchIdx := -1
		for i, n := range existing {
			if target.matches(n.View) {
				matchIdx = i
				break
			}
		}
		if matchIdx < 0 {
			return map[string]any{"removed": false, "target": target.ID, "type": target.Kind}, clierr.EffectNone, nil
		}
		favID := existing[matchIdx].View.ID
		var deleted struct {
			EntityID string `json:"entityId"`
		}
		if err := mutate(rt, client, `mutation RemoveFavorite($id: String!) { favoriteDelete(id: $id) { success entityId } }`,
			map[string]any{"id": favID}, "favoriteDelete", "Favorite removal", &deleted); err != nil {
			return nil, clierr.As(err).Effect, err
		}
		if !strings.EqualFold(deleted.EntityID, favID) {
			return nil, clierr.EffectApplied, receiptMismatch("Favorite removal")
		}
		existing = append(existing[:matchIdx], existing[matchIdx+1:]...)
		return map[string]any{"id": favID, "removed": true, "target": target.ID, "type": target.Kind}, clierr.EffectApplied, nil
	}

	return runFavoriteTargets(rt, c.Targets, "Removed favorite", doOne)
}

func favoriteQuietIdentifier(t string, data any) string {
	if n, ok := data.(passNode[favoriteRow]); ok {
		if iss, ok := n.Raw["issue"].(map[string]any); ok {
			if ident, _ := iss["identifier"].(string); ident != "" {
				return ident
			}
		}
		if proj, ok := n.Raw["project"].(map[string]any); ok {
			if slug, _ := proj["slugId"].(string); slug != "" {
				return slug
			}
		}
	}
	return t
}

// runFavoriteTargets prints a single target's receipt directly and streams
// several targets (or any --jsonl run) through runTargets.
func runFavoriteTargets(rt *Runtime, targets []string, verb string, doOne func(string) (any, clierr.Effect, error)) error {
	textLine := func(t string, eff clierr.Effect) string { return fmt.Sprintf("%s: %s (%s)", verb, t, eff) }
	if len(targets) > 1 || rt.Root.JSONL {
		return runTargets(rt, targets, doOne, textLine, favoriteQuietIdentifier)
	}
	data, eff, err := doOne(targets[0])
	rt.recordEffect(eff)
	if err != nil {
		return err
	}
	if rt.Root.JSON {
		return emitReceipt(rt, writeReceipt{Effect: eff, Data: data})
	}
	if rt.Root.Quiet {
		if eff == clierr.EffectApplied {
			_, _ = fmt.Fprintln(rt.Stdout, favoriteQuietIdentifier(targets[0], data))
		}
		return nil
	}
	_, _ = fmt.Fprintln(rt.Stdout, rt.sanitizeLine(textLine(targets[0], eff)))
	return nil
}
