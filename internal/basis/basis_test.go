package basis_test

import (
	"testing"

	"github.com/jihuanshe/linear/internal/basis"
)

func TestTextTokenCollisionResistance(t *testing.T) {
	empty := ""
	hello := "hello"
	tokens := map[string]string{
		"missing":     basis.TextToken("ws1", "Issue", "id1", "description", false, nil),
		"null":        basis.TextToken("ws1", "Issue", "id1", "description", true, nil),
		"empty":       basis.TextToken("ws1", "Issue", "id1", "description", true, &empty),
		"hello":       basis.TextToken("ws1", "Issue", "id1", "description", true, &hello),
		"other-ws":    basis.TextToken("ws2", "Issue", "id1", "description", true, &empty),
		"other-type":  basis.TextToken("ws1", "Document", "id1", "description", true, &empty),
		"other-id":    basis.TextToken("ws1", "Issue", "id2", "description", true, &empty),
		"other-field": basis.TextToken("ws1", "Issue", "id1", "content", true, &empty),
	}
	seen := map[string]string{}
	for name, tok := range tokens {
		if prev, dup := seen[tok]; dup {
			t.Fatalf("token collision between %s and %s: %s", prev, name, tok)
		}
		seen[tok] = name
	}
}

func TestParseBaseDocumentRejectsProjected(t *testing.T) {
	projected := []byte(`{"data":{"id":"1"},"meta":{"organization":{"id":"o1"},"fields":["id"]}}`)
	if _, err := basis.ParseBaseDocument(projected); err == nil {
		t.Fatal("expected projected snapshot to be rejected as --base-file")
	}
	valid := []byte(`{"data":{"id":"1","description":"hi"},"meta":{"organization":{"id":"o1"},"hashes":{"description":"v2:abc"}}}`)
	doc, err := basis.ParseBaseDocument(valid)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := doc.ValidateBinding("o1", "1"); err != nil {
		t.Fatalf("binding failed: %v", err)
	}
	if err := doc.ValidateBinding("o2", "1"); err == nil {
		t.Fatal("expected wrong workspace to conflict")
	}
	if err := doc.ValidateBinding("o1", "2"); err == nil {
		t.Fatal("expected wrong object ID to conflict")
	}
}
