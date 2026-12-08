package aichat

import (
	"strings"
	"testing"
)

func TestPrefixReport(t *testing.T) {
	tr := &transcript{}
	a := []oaMessage{{Role: "system", Content: "s"}, {Role: "user", Content: "one"}}
	if got := tr.prefixReport(a, nil); !strings.Contains(got, "first request") {
		t.Fatal(got)
	}
	b := append(append([]oaMessage{}, a...), oaMessage{Role: "assistant", Content: "two"})
	if got := tr.prefixReport(b, nil); !strings.Contains(got, "prefix stable") {
		t.Fatalf("appending must keep the prefix: %s", got)
	}
	c := append([]oaMessage{}, b...)
	c[1] = oaMessage{Role: "user", Content: strings.Repeat("rewritten ", 20)}
	if got := tr.prefixReport(c, nil); !strings.Contains(got, "PREFIX BROKE") {
		t.Fatalf("a rewritten message must be reported: %s", got)
	}
}
