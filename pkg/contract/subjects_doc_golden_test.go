package contract

import (
	_ "embed"
	"strings"
	"testing"
)

//go:embed SUBJECTS.md
var committedSubjectsDoc []byte

// TestSubjectsDocMatchesCommitted is the anti-drift guard for SUBJECTS.md: it
// re-renders the page from the eventbus and command registries and asserts the
// result is byte-identical to the committed file.
func TestSubjectsDocMatchesCommitted(t *testing.T) {
	got, err := MarshalSubjectsDoc()
	if err != nil {
		t.Fatalf("MarshalSubjectsDoc: %v", err)
	}
	if string(got) != string(committedSubjectsDoc) {
		t.Errorf("SUBJECTS.md is out of date with the pkg/contract registries.\n" +
			"Run `go generate ./pkg/contract` and commit the result.")
	}
}

// TestSubjectsDocCoversEverySubject asserts the page lists each registry
// subject and links only to payload sections it actually renders.
func TestSubjectsDocCoversEverySubject(t *testing.T) {
	got, err := MarshalSubjectsDoc()
	if err != nil {
		t.Fatalf("MarshalSubjectsDoc: %v", err)
	}
	doc := string(got)
	for _, registry := range []orderedObject{eventbusContract(), commandsContract()} {
		for _, e := range registry.obj("subjects") {
			subject := e.Value.(orderedObject).str("subject")
			if !strings.Contains(doc, "| `"+subject+"` |") {
				t.Errorf("subject %q missing from SUBJECTS.md", subject)
			}
		}
	}
	for _, part := range strings.Split(doc, "](#")[1:] {
		anchor := part[:strings.Index(part, ")")]
		found := false
		for _, line := range strings.Split(doc, "\n") {
			if strings.HasPrefix(line, "### ") && strings.ToLower(line[4:]) == anchor {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("link to #%s has no payload section", anchor)
		}
	}
}
