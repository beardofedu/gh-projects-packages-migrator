package cli

import (
	"bytes"
	"context"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// TestReferenceDocsMatchFlags keeps docs/reference.html in sync with each
// command's real flag set.
func TestReferenceDocsMatchFlags(t *testing.T) {
	data, err := os.ReadFile("../../docs/reference.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(data)
	usageFlag := regexp.MustCompile(`(?m)^  -([a-z-]+)`)
	docFlag := regexp.MustCompile(`<code>--([a-z-]+)</code>`)
	for _, command := range [][2]string{
		{"projects", "export"}, {"projects", "import"}, {"projects", "migrate"}, {"packages", "migrate"},
	} {
		var usage bytes.Buffer
		if err := Run(context.Background(), []string{command[0], command[1], "--help"}, &bytes.Buffer{}, &usage); err != nil {
			t.Fatal(err)
		}
		want := map[string]bool{}
		for _, m := range usageFlag.FindAllStringSubmatch(usage.String(), -1) {
			want[m[1]] = true
		}
		if len(want) == 0 {
			t.Fatalf("%s %s: no flags parsed from usage", command[0], command[1])
		}

		start := strings.Index(page, `<section id="`+command[0]+"-"+command[1]+`">`)
		if start < 0 {
			t.Fatalf("reference.html has no section for %s %s", command[0], command[1])
		}
		section := page[start:]
		section = section[:strings.Index(section, "</section>")]
		got := map[string]bool{}
		for _, m := range docFlag.FindAllStringSubmatch(section, -1) {
			got[m[1]] = true
		}

		var missing, extra []string
		for f := range want {
			if !got[f] {
				missing = append(missing, f)
			}
		}
		for f := range got {
			if !want[f] {
				extra = append(extra, f)
			}
		}
		sort.Strings(missing)
		sort.Strings(extra)
		if len(missing) > 0 || len(extra) > 0 {
			t.Errorf("%s %s: undocumented flags %v; documented but nonexistent flags %v", command[0], command[1], missing, extra)
		}
	}
}
