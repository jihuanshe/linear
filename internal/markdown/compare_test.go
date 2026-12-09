package markdown_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/jihuanshe/linear/internal/markdown"
)

type corpusFile struct {
	SchemaVersion int          `json:"schemaVersion"`
	Oracle        string       `json:"oracle"`
	Cases         []corpusCase `json:"cases"`
}

type corpusCase struct {
	Name                       string          `json:"name"`
	Category                   string          `json:"category"`
	CriticalFalsePositiveGuard bool            `json:"criticalFalsePositiveGuard"`
	Written                    string          `json:"written"`
	Actual                     string          `json:"actual"`
	Expected                   markdown.Result `json:"expected"`
	Source                     string          `json:"source"`
}

func TestGoldenCorpus(t *testing.T) {
	path := filepath.Join("..", "..", "conformance", "fixtures", "markdown-equivalence.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden corpus: %v", err)
	}
	var corpus corpusFile
	if err := json.Unmarshal(raw, &corpus); err != nil {
		t.Fatalf("parse golden corpus: %v", err)
	}
	if len(corpus.Cases) == 0 {
		t.Fatal("golden corpus is empty")
	}

	var exactMatch, falsePositives, criticalFP, falseNegatives int
	for _, tc := range corpus.Cases {
		got := markdown.Compare(tc.Written, tc.Actual)
		if got == tc.Expected {
			exactMatch++
			continue
		}
		if tc.Expected == markdown.Different && got != markdown.Different {
			falsePositives++
			if tc.CriticalFalsePositiveGuard {
				criticalFP++
			}
			t.Errorf("FALSE POSITIVE (critical=%v) [%s] %q: got %q, want %q",
				tc.CriticalFalsePositiveGuard, tc.Category, tc.Name, got, tc.Expected)
		} else if tc.Expected == markdown.Normalized && got == markdown.Different {
			falseNegatives++
			t.Errorf("FALSE NEGATIVE [%s] %q: got %q, want %q",
				tc.Category, tc.Name, got, tc.Expected)
		} else {
			t.Errorf("MISMATCH [%s] %q: got %q, want %q",
				tc.Category, tc.Name, got, tc.Expected)
		}
	}
	t.Logf("corpus=%d matched=%d falsePositives=%d criticalFP=%d falseNegatives=%d",
		len(corpus.Cases), exactMatch, falsePositives, criticalFP, falseNegatives)
}
