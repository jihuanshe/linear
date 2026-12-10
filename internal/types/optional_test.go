package types_test

import (
	"testing"

	"github.com/jihuanshe/linear/internal/types"
)

type sampleInput struct {
	Title       types.Optional[string]   `json:"title"`
	Description types.Nullable[string]   `json:"description"`
	Estimate    types.Nullable[int]      `json:"estimate"`
	Priority    types.Optional[int]      `json:"priority"`
	LabelIDs    types.Optional[[]string] `json:"labelIds"`
	Omitted     types.Nullable[string]   `json:"omitted"`
}

func TestMarshalInputFourStates(t *testing.T) {
	in := sampleInput{
		Title:       types.Some(""),
		Description: types.NullOf[string](),
		Estimate:    types.ValueOf(0),
		Priority:    types.Some(0),
		LabelIDs:    types.Some([]string(nil)),
	}
	raw, err := types.MarshalInput(in)
	if err != nil {
		t.Fatalf("MarshalInput: %v", err)
	}
	want := `{"title":"","description":null,"estimate":0,"priority":0,"labelIds":[]}`
	if string(raw) != want {
		t.Fatalf("got  %s\nwant %s", raw, want)
	}
}

func TestPresenceAndSemanticEquality(t *testing.T) {
	pm, err := types.ParsePresenceMap([]byte(`{"a":null,"b":"\u003c","big":9007199254740993}`))
	if err != nil {
		t.Fatal(err)
	}
	if pm.Has("missing") || !pm.Has("a") {
		t.Fatalf("presence check failed: %+v", pm)
	}
	vb, ok, err := pm.Decode("b")
	if err != nil || !ok || !types.SemanticEqual(vb, "<") {
		t.Fatalf("unicode escape equality failed: %#v", vb)
	}
	big1, _, _ := pm.Decode("big")
	big2, _ := types.DecodePreservingNumbers([]byte("9007199254740992"))
	if types.SemanticEqual(big1, big2) {
		t.Fatal("lost integer precision on 2^53+1 vs 2^53")
	}
	if !types.SetEqual([]string{"b", "a", "a"}, []string{"a", "b"}) {
		t.Fatal("SetEqual should ignore order and duplicates")
	}
}
