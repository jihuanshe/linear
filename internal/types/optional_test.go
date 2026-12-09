package types_test

import (
	"encoding/json"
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

func TestCustomScalarsJSONAndJSONObject(t *testing.T) {
	// scalar JSON encodes as a stringified JSON literal (using MarshalJSON directly
	// because stdlib json.Marshal re-escapes HTML characters unless SetEscapeHTML(false)).
	js := types.JSONString{Value: map[string]any{"k": "<v>"}}
	rawJS, err := js.MarshalJSON()
	if err != nil {
		t.Fatalf("marshal JSONString: %v", err)
	}
	if string(rawJS) != `"{\"k\":\"<v>\"}"` {
		t.Fatalf("JSONString wire = %s", rawJS)
	}
	var backJS types.JSONString
	if err := json.Unmarshal(rawJS, &backJS); err != nil {
		t.Fatalf("unmarshal JSONString: %v", err)
	}
	if !types.SemanticEqual(backJS.Value, map[string]any{"k": "<v>"}) {
		t.Fatalf("JSONString decoded = %#v", backJS.Value)
	}

	// scalar JSONObject encodes as an embedded JSON object.
	jo := types.JSONObject{"a": 1, "b": "x<y"}
	rawJO, err := jo.MarshalJSON()
	if err != nil {
		t.Fatalf("marshal JSONObject: %v", err)
	}
	if string(rawJO) != `{"a":1,"b":"x<y"}` {
		t.Fatalf("JSONObject wire = %s", rawJO)
	}
	var backJO types.JSONObject
	if err := json.Unmarshal(rawJO, &backJO); err != nil {
		t.Fatalf("unmarshal JSONObject: %v", err)
	}
	if !types.SemanticEqual(map[string]any(backJO), map[string]any{"b": "x<y", "a": 1}) {
		t.Fatalf("JSONObject decoded = %#v", backJO)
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
