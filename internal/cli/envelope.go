package cli

import (
	"encoding/json"

	"github.com/jihuanshe/linear/internal/clierr"
	"github.com/jihuanshe/linear/internal/output"
)

// orgMeta identifies the workspace that owns an entity.
type orgMeta struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	URLKey string `json:"urlKey"`
}

// entityEnvelope is the `--json` shape of single-entity reads (SPEC §4.1).
type entityEnvelope struct {
	Data any        `json:"data"`
	Meta entityMeta `json:"meta"`
}

type entityMeta struct {
	Organization orgMeta           `json:"organization"`
	Hashes       map[string]string `json:"hashes,omitempty"`
	Omitted      []string          `json:"omitted,omitempty"`
}

// listEnvelope is the `--json` shape of list commands (SPEC §4.3).
type listEnvelope[T any] struct {
	Nodes    []T       `json:"nodes"`
	PageInfo PageInfo  `json:"pageInfo"`
	Meta     *listMeta `json:"meta,omitempty"`
}

type listMeta struct {
	Organization orgMeta   `json:"organization"`
	Team         *teamMeta `json:"team,omitempty"`
}

// linearRef holds the identifying fields of a nested Linear object (user,
// state, team, issue, project, ...). Missing, null or mistyped fields stay "".
type linearRef struct {
	ID              string `json:"id"`
	Key             string `json:"key"`
	Name            string `json:"name"`
	DisplayName     string `json:"displayName"`
	UserDisplayName string `json:"userDisplayName"`
	Identifier      string `json:"identifier"`
	Title           string `json:"title"`
	Type            string `json:"type"`
	SubType         string `json:"subType"`
}

// linearNode is the typed view of a single Linear object (detail, receipt or
// one sub-connection row) the CLI reads for text output and matching. Lists
// that keep every node use small per-command *Row views instead. `status` is left
// out because Linear uses it as both an object and a string enum.
type linearNode struct {
	linearRef
	SlugID           string    `json:"slugId"`
	URL              string    `json:"url"`
	Description      string    `json:"description"`
	Content          string    `json:"content"`
	Body             string    `json:"body"`
	QuotedText       string    `json:"quotedText"`
	Color            string    `json:"color"`
	Health           string    `json:"health"`
	StartDate        string    `json:"startDate"`
	TargetDate       string    `json:"targetDate"`
	CreatedAt        string    `json:"createdAt"`
	UpdatedAt        string    `json:"updatedAt"`
	ResolvedAt       string    `json:"resolvedAt"`
	ToTitle          string    `json:"toTitle"`
	Trashed          bool      `json:"trashed"`
	State            linearRef `json:"state"`
	Lead             linearRef `json:"lead"`
	Owner            linearRef `json:"owner"`
	User             linearRef `json:"user"`
	ExternalUser     linearRef `json:"externalUser"`
	Actor            linearRef `json:"actor"`
	BotActor         linearRef `json:"botActor"`
	Parent           linearRef `json:"parent"`
	Issue            linearRef `json:"issue"`
	RelatedIssue     linearRef `json:"relatedIssue"`
	Project          linearRef `json:"project"`
	Initiative       linearRef `json:"initiative"`
	ResolvingComment linearRef `json:"resolvingComment"`
	FromState        linearRef `json:"fromState"`
	ToState          linearRef `json:"toState"`
	ToAssignee       linearRef `json:"toAssignee"`
	FromDelegate     linearRef `json:"fromDelegate"`
	ToDelegate       linearRef `json:"toDelegate"`
	FromProject      linearRef `json:"fromProject"`
	ToProject        linearRef `json:"toProject"`
}

// commentAuthorName resolves the human-readable author label for a comment,
// falling back from workspace user to external user and bot actor.
func commentAuthorName(n linearNode) string {
	for _, candidate := range []string{
		n.User.Name,
		n.User.DisplayName,
		n.ExternalUser.DisplayName,
		n.ExternalUser.Name,
		n.BotActor.Name,
		n.BotActor.UserDisplayName,
		n.BotActor.Type,
	} {
		if candidate != "" {
			return candidate
		}
	}
	return ""
}

// objectStatusNode is a node whose `status` is an object (projects).
type objectStatusNode struct {
	linearNode
	Status linearRef `json:"status"`
}

// enumStatusNode is a node whose `status` is a string enum (initiatives,
// project milestones).
type enumStatusNode struct {
	linearNode
	Status string `json:"status"`
}

// passNode is a Linear object that is emitted exactly as decoded (Raw) while
// the CLI reads the fields it needs from a typed View of the same JSON. A View
// field of the wrong JSON type stays zero, as a missing field does.
type passNode[V any] struct {
	Raw  map[string]any
	View V
}

func (n *passNode[V]) UnmarshalJSON(b []byte) error {
	if err := json.Unmarshal(b, &n.Raw); err != nil {
		return err
	}
	_ = json.Unmarshal(b, &n.View)
	return nil
}

func (n passNode[V]) MarshalJSON() ([]byte, error) {
	return output.MarshalJSON(n.Raw, false)
}

// writeReceipt is the `--json` success shape of writes (SPEC §4.5).
type writeReceipt struct {
	OK           bool          `json:"ok"`
	Effect       clierr.Effect `json:"effect"`
	Data         any           `json:"data"`
	Changes      []changeEntry `json:"changes,omitempty"`
	Verification *verification `json:"verification,omitempty"`
}

type changeEntry struct {
	Field   string `json:"field"`
	Verdict string `json:"verdict"`
	Value   any    `json:"value,omitempty"`
}

type verification struct {
	Status           string   `json:"status"`
	NormalizedFields []string `json:"normalizedFields,omitempty"`
}

func emitReceipt(rt *Runtime, r writeReceipt) error {
	r.OK = true
	return output.EmitJSON(rt.Stdout, r, rt.outputOptions(false))
}
