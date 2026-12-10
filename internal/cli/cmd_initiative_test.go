package cli

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestInitiativeWorkspaceURLCheck(t *testing.T) {
	const initID = "40000000-0000-4000-8000-000000000001"
	const initSlug = "init11111111"

	var initQueries, muts atomic.Int32
	var gotLookupID string
	name := "Reliability"
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		switch {
		case strings.Contains(req.Query, "ActiveOrgURLKey"):
			_, _ = w.Write([]byte(`{"data":{"organization":{"urlKey":"kadoraba"}}}`))
		case strings.Contains(req.Query, "initiativeUpdate"):
			muts.Add(1)
			inp := req.Variables["input"].(map[string]any)
			if v, ok := inp["name"].(string); ok {
				name = v
			}
			_, _ = w.Write([]byte(`{"data":{"initiativeUpdate":{"success":true,"initiative":{"id":"` + initID + `","slugId":"` + initSlug + `","name":"` + name + `","status":"Planned"}}}}`))
		case strings.Contains(req.Query, "GetInitiative"), strings.Contains(req.Query, "InitiativeSnap"), strings.Contains(req.Query, "InitiativeWeb"):
			initQueries.Add(1)
			gotLookupID, _ = req.Variables["id"].(string)
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"Kadoraba","urlKey":"kadoraba"},"initiative":{"id":"` + initID + `","slugId":"` + initSlug + `","name":"` + name + `","description":"d","content":"c","status":"Planned","url":"https://linear.app/kadoraba/initiative/reliability-` + initSlug + `"}}}`))
		default:
			t.Fatalf("unexpected query: %s", req.Query)
		}
	})

	crossURL := "https://linear.app/otherws/initiative/reliability-" + initSlug
	for _, args := range [][]string{
		{"initiative", "get", crossURL, "--json"},
		{"initiative", "get", crossURL, "--web", "--json"},
		{"initiative", "update", crossURL, "--name", "Hijack", "--unprotected", "--json"},
	} {
		rc, out, _ := runCLI("", args...)
		if rc != 6 || initQueries.Load() != 0 || muts.Load() != 0 {
			t.Fatalf("%v: expected exit 6 with 0 initiative queries and 0 mutations, got rc=%d queries=%d muts=%d out=%s", args, rc, initQueries.Load(), muts.Load(), out)
		}
		if !strings.Contains(out, `"code":"ConflictError"`) {
			t.Fatalf("%v: expected ConflictError, got %s", args, out)
		}
	}

	sameURL := "https://linear.app/kadoraba/initiative/reliability-" + initSlug
	rc, out, errOut := runCLI("", "initiative", "get", sameURL, "--json")
	if rc != 0 || gotLookupID != initSlug {
		t.Fatalf("same-workspace initiative get failed: rc=%d id=%q out=%s err=%s", rc, gotLookupID, out, errOut)
	}
	rc, out, errOut = runCLI("", "initiative", "update", sameURL, "--name", "Reliability v2", "--json")
	if rc != 0 || muts.Load() != 1 {
		t.Fatalf("same-workspace initiative update failed: rc=%d muts=%d out=%s err=%s", rc, muts.Load(), out, errOut)
	}
}

func TestInitiativeUpdateValidationDateDescriptionColor(t *testing.T) {
	const initID = "40000000-0000-4000-8000-000000000001"
	var reqs atomic.Int32
	curDesc := "old"
	curTarget := ""
	curColor := ""
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		reqs.Add(1)
		switch {
		case strings.Contains(req.Query, "initiativeUpdate"):
			inp := req.Variables["input"].(map[string]any)
			if v, ok := inp["description"].(string); ok {
				curDesc = v
			}
			if v, ok := inp["targetDate"].(string); ok {
				curTarget = v
			}
			if v, ok := inp["color"].(string); ok {
				curColor = v
			}
			_, _ = w.Write([]byte(`{"data":{"initiativeUpdate":{"success":true,"initiative":{"id":"` + initID + `","slugId":"i1","name":"Init","status":"Planned","description":"` + curDesc + `"}}}}`))
		default:
			td, col := "null", "null"
			if curTarget != "" {
				td = `"` + curTarget + `"`
			}
			if curColor != "" {
				col = `"` + curColor + `"`
			}
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"initiative":{"id":"` + initID + `","slugId":"i1","name":"Init","description":"` + curDesc + `","content":"","status":"Planned","targetDate":` + td + `,"color":` + col + `}}}`))
		}
	})

	tooLongASCII := strings.Repeat("a", 256)
	tooLongCJK := strings.Repeat("中", 256)
	descFile := writeTemp(t, "desc.txt", tooLongCJK)

	for _, args := range [][]string{
		{"initiative", "update", initID, "--target-date", "2026-02-30", "--json"},
		{"initiative", "update", initID, "--target-date", "not-a-date", "--json"},
		{"initiative", "update", initID, "--target-date", "2026-2-5", "--json"},
		{"initiative", "update", initID, "--description", tooLongASCII, "--unprotected", "--json"},
		{"initiative", "update", initID, "--description", tooLongCJK, "--unprotected", "--json"},
		{"initiative", "update", initID, "--description-file", descFile, "--unprotected", "--json"},
		{"initiative", "update", initID, "--color", "not-a-color", "--json"},
		{"initiative", "update", initID, "--color", "5E6AD2", "--json"},
		{"initiative", "update", initID, "--color", "#1234", "--json"},
		{"initiative", "update", initID, "--color", "#gggggg", "--json"},
	} {
		rc, out, _ := runCLI("", args...)
		if rc != 2 || reqs.Load() != 0 {
			t.Fatalf("%v: expected offline exit 2 with 0 requests, got rc=%d reqs=%d out=%s", args, rc, reqs.Load(), out)
		}
		if !strings.Contains(out, `"code":"ValidationError"`) || !strings.Contains(out, `"effect":"none"`) {
			t.Fatalf("%v: unexpected error envelope: %s", args, out)
		}
	}

	// Description length error suggests --content / --content-file like project update.
	_, out, _ := runCLI("", "initiative", "update", initID, "--description", tooLongCJK, "--unprotected", "--json")
	if !strings.Contains(out, "--content") {
		t.Fatalf("expected --content suggestion in description length error, got %s", out)
	}

	// Valid 255-rune CJK description, valid calendar date, and valid #RGB / #RRGGBB colors succeed.
	okDesc := strings.Repeat("中", 255)
	rc, out, errOut := runCLI("", "initiative", "update", initID, "--description", okDesc, "--target-date", "2026-03-15", "--color", "#5E6AD2", "--unprotected", "--json")
	if rc != 0 {
		t.Fatalf("valid initiative update failed: rc=%d out=%s err=%s", rc, out, errOut)
	}
	rc, out, errOut = runCLI("", "initiative", "update", initID, "--color", "#f0a", "--json")
	if rc != 0 {
		t.Fatalf("valid #RGB color failed: rc=%d out=%s err=%s", rc, out, errOut)
	}
}

func TestInitiativeUpdateEmptyNameAndEmptyContentValidation(t *testing.T) {
	const initID = "40000000-0000-4000-8000-000000000001"
	var reqs, muts atomic.Int32
	curDesc := "short summary"
	curContent := "whole content"
	serveLinear(t, func(w http.ResponseWriter, _ *http.Request, req gqlRequest) {
		reqs.Add(1)
		switch {
		case strings.Contains(req.Query, "initiativeUpdate"):
			muts.Add(1)
			inp := req.Variables["input"].(map[string]any)
			if v, ok := inp["description"].(string); ok {
				curDesc = v
			}
			if v, ok := inp["content"].(string); ok {
				curContent = v
			}
			_, _ = w.Write([]byte(`{"data":{"initiativeUpdate":{"success":true,"initiative":{"id":"` + initID + `","slugId":"i1","name":"Init","status":"Planned","description":"` + curDesc + `"}}}}`))
		default:
			_, _ = w.Write([]byte(`{"data":{"organization":{"id":"org1","name":"K","urlKey":"k"},"initiative":{"id":"` + initID + `","slugId":"i1","name":"Init","description":"` + curDesc + `","content":"` + curContent + `","status":"Planned"}}}`))
		}
	})

	emptyFile := writeTemp(t, "empty.md", "")
	for _, args := range [][]string{
		{"initiative", "update", initID, "--name", "", "--json"},
		{"initiative", "update", initID, "--name", "   ", "--json"},
		{"initiative", "update", initID, "--content", "", "--unprotected", "--json"},
		{"initiative", "update", initID, "--content-file", emptyFile, "--unprotected", "--json"},
	} {
		rc, out, _ := runCLI("", args...)
		if rc != 2 || reqs.Load() != 0 {
			t.Fatalf("%v: expected offline exit 2 with 0 requests, got rc=%d reqs=%d out=%s", args, rc, reqs.Load(), out)
		}
		if !strings.Contains(out, `"code":"ValidationError"`) || !strings.Contains(out, `"effect":"none"`) {
			t.Fatalf("%v: unexpected error envelope: %s", args, out)
		}
	}

	// --replace-old removing all content fails before any mutation.
	rc, out, _ := runCLI("", "initiative", "update", initID, "--replace-old", "whole content", "--replace-new", "", "--unprotected", "--json")
	if rc != 2 || muts.Load() != 0 {
		t.Fatalf("replace to empty: expected exit 2 with 0 mutations, got rc=%d muts=%d out=%s", rc, muts.Load(), out)
	}
	if !strings.Contains(out, `"code":"ValidationError"`) || !strings.Contains(out, `"effect":"none"`) {
		t.Fatalf("replace to empty: unexpected error envelope: %s", out)
	}

	// Clearing --description to "" works on Linear and must remain allowed.
	rc, out, errOut := runCLI("", "initiative", "update", initID, "--description", "", "--unprotected", "--json")
	if rc != 0 || muts.Load() != 1 || curDesc != "" {
		t.Fatalf("clear description: expected exit 0 with 1 mutation and empty desc, got rc=%d muts=%d desc=%q out=%s err=%s", rc, muts.Load(), curDesc, out, errOut)
	}
}
