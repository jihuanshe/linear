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
	Hashes       map[string]string `json:"hashes"`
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
	ID          string `json:"id"`
	Key         string `json:"key"`
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
	Identifier  string `json:"identifier"`
	Title       string `json:"title"`
	Type        string `json:"type"`
	FolderName  string `json:"folderName"`
}

// linearNode is the typed view of the Linear list, sub-connection and receipt
// nodes the CLI reads for text, quiet output and matching. `status` is left
// out because Linear uses it as both an object and a string enum.
type linearNode struct {
	linearRef
	SlugID            string    `json:"slugId"`
	URL               string    `json:"url"`
	Description       string    `json:"description"`
	Content           string    `json:"content"`
	Body              string    `json:"body"`
	Color             string    `json:"color"`
	Email             string    `json:"email"`
	Health            string    `json:"health"`
	StartDate         string    `json:"startDate"`
	TargetDate        string    `json:"targetDate"`
	CreatedAt         string    `json:"createdAt"`
	UpdatedAt         string    `json:"updatedAt"`
	ResolvedAt        string    `json:"resolvedAt"`
	LastSeen          string    `json:"lastSeen"`
	DisableReason     string    `json:"disableReason"`
	ToTitle           string    `json:"toTitle"`
	TriageEnabled     bool      `json:"triageEnabled"`
	Trashed           bool      `json:"trashed"`
	Team              linearRef `json:"team"`
	DefaultIssueState linearRef `json:"defaultIssueState"`
	State             linearRef `json:"state"`
	Assignee          linearRef `json:"assignee"`
	Lead              linearRef `json:"lead"`
	Owner             linearRef `json:"owner"`
	User              linearRef `json:"user"`
	Actor             linearRef `json:"actor"`
	BotActor          linearRef `json:"botActor"`
	Parent            linearRef `json:"parent"`
	Issue             linearRef `json:"issue"`
	RelatedIssue      linearRef `json:"relatedIssue"`
	Project           linearRef `json:"project"`
	Initiative        linearRef `json:"initiative"`
	ResolvingComment  linearRef `json:"resolvingComment"`
	FromState         linearRef `json:"fromState"`
	ToState           linearRef `json:"toState"`
	ToAssignee        linearRef `json:"toAssignee"`
	FromProject       linearRef `json:"fromProject"`
	ToProject         linearRef `json:"toProject"`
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
