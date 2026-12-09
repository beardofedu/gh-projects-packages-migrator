package projects

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/beardofedu/gh-projects-packages-migrator/internal/github"
)

func testClient(t *testing.T, fn func(string, map[string]any) any) *github.Client {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{"data": fn(request.Query, request.Variables)}); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(s.Close)
	return github.New(s.URL, "test-token")
}

func fixture() Archive {
	n := 0.0
	a := Archive{Version: 1, Project: Project{Title: "Roadmap", Readme: "Read me", Closed: true}}
	a.Project.Fields = []Field{
		{ID: "title", Name: "Title", DataType: "TITLE"},
		{ID: "status", Name: "Status", DataType: "SINGLE_SELECT", Options: []Option{{Name: "Done", Color: "GREEN", Description: "Complete"}}},
		{ID: "estimate", Name: "Estimate", DataType: "NUMBER"},
		{ID: "date", Name: "Due", DataType: "DATE"},
		{ID: "text", Name: "Notes", DataType: "TEXT"},
	}
	item := Item{ID: "source-item", IsArchived: true, Content: &Content{Type: "DraftIssue", Title: "Plan", Body: "Body"}}
	item.FieldValues.Nodes = []Value{
		{Type: "ProjectV2ItemFieldNumberValue", Number: &n, Field: a.Project.Fields[2]},
		{Type: "ProjectV2ItemFieldSingleSelectValue", Name: "Done", Field: a.Project.Fields[1]},
		{Type: "ProjectV2ItemFieldDateValue", Date: "2026-12-09", Field: a.Project.Fields[3]},
		{Type: "ProjectV2ItemFieldTextValue", Text: "", Field: a.Project.Fields[4]},
	}
	a.Project.Items = []Item{item}
	return a
}

func TestImportDryRunAndApply(t *testing.T) {
	for _, apply := range []bool{false, true} {
		t.Run(fmt.Sprint(apply), func(t *testing.T) {
			var mutations []string
			var fieldValues []map[string]any
			c := testClient(t, func(q string, v map[string]any) any {
				if strings.HasPrefix(q, "mutation") {
					mutations = append(mutations, q)
					input := v["input"].(map[string]any)
					switch {
					case strings.Contains(q, "createProjectV2("):
						return map[string]any{"createProjectV2": map[string]any{"projectV2": map[string]string{"id": "target", "url": "https://example.com/projects/1"}}}
					case strings.Contains(q, "createProjectV2Field("):
						return map[string]any{"createProjectV2Field": map[string]any{"projectV2Field": Field{ID: "target-" + input["name"].(string), Name: input["name"].(string), DataType: input["dataType"].(string)}}}
					case strings.Contains(q, "updateProjectV2Field("):
						options := input["singleSelectOptions"].([]any)
						if options[0].(map[string]any)["name"] != "Done" {
							t.Error("status options not preserved")
						}
						return map[string]any{"updateProjectV2Field": map[string]any{"projectV2Field": Field{ID: "target-status", Name: "Status", DataType: "SINGLE_SELECT", Options: []Option{{ID: "target-done", Name: "Done"}}}}}
					case strings.Contains(q, "addProjectV2DraftIssue("):
						return map[string]any{"addProjectV2DraftIssue": map[string]any{"projectItem": map[string]string{"id": "target-item"}}}
					case strings.Contains(q, "updateProjectV2ItemFieldValue("):
						fieldValues = append(fieldValues, input)
						return map[string]any{"updateProjectV2ItemFieldValue": map[string]any{"projectV2Item": map[string]string{"id": "target-item"}}}
					case strings.Contains(q, "archiveProjectV2Item("):
						return map[string]any{"archiveProjectV2Item": map[string]any{"item": map[string]string{"id": "target-item"}}}
					case strings.Contains(q, "updateProjectV2("):
						if p, ok := input["public"]; ok && p != false {
							t.Error("project must remain private")
						}
						return map[string]any{"updateProjectV2": map[string]any{"projectV2": map[string]string{"id": "target"}}}
					default:
						t.Fatalf("unexpected mutation: %s", q)
					}
				}
				if strings.Contains(q, "owner:organization") {
					return map[string]any{"owner": map[string]string{"id": "org"}}
				}
				return map[string]any{"node": map[string]any{"fields": map[string]any{"nodes": []Field{{ID: "target-status", Name: "Status", DataType: "SINGLE_SELECT"}}}}}
			})
			var out bytes.Buffer
			err := Import(context.Background(), c, fixture(), ImportConfig{Owner: "target-org", OwnerType: "organization", Apply: apply}, &out)
			if err != nil {
				t.Fatal(err)
			}
			if !apply && len(mutations) != 0 {
				t.Fatal("dry run wrote data")
			}
			if apply {
				if len(fieldValues) != 4 {
					t.Fatalf("expected four field writes, got %d", len(fieldValues))
				}
				if fieldValues[0]["value"].(map[string]any)["number"] != float64(0) {
					t.Error("zero number lost")
				}
				if fieldValues[1]["value"].(map[string]any)["singleSelectOptionId"] != "target-done" {
					t.Error("used source option ID")
				}
				if !strings.Contains(mutations[len(mutations)-1], "updateProjectV2(") {
					t.Error("closed state should be restored last")
				}
			}
		})
	}
}

func TestImportRenamesGeneratedStatusForSupportedNonSelectStatusFields(t *testing.T) {
	for _, fieldType := range []string{"TEXT", "NUMBER"} {
		t.Run(fieldType, func(t *testing.T) {
			a := fixture()
			a.Project.Fields[1] = Field{ID: "status", Name: "Status", DataType: fieldType}
			a.Project.Fields = append(a.Project.Fields, Field{ID: "other-status", Name: "Status (default)", DataType: "TEXT"})
			statusValue := Value{Field: a.Project.Fields[1]}
			if fieldType == "TEXT" {
				statusValue.Type = "ProjectV2ItemFieldTextValue"
				statusValue.Text = "In progress"
			} else {
				number := 2.0
				statusValue.Type = "ProjectV2ItemFieldNumberValue"
				statusValue.Number = &number
			}
			a.Project.Items[0].FieldValues.Nodes[1] = statusValue

			renamedDefault := ""
			createdStatus := false
			statusValueFieldID := ""
			c := testClient(t, func(q string, v map[string]any) any {
				if strings.HasPrefix(q, "mutation") {
					input := v["input"].(map[string]any)
					switch {
					case strings.Contains(q, "createProjectV2("):
						return map[string]any{"createProjectV2": map[string]any{"projectV2": map[string]string{"id": "target", "url": "https://example.com/projects/1"}}}
					case strings.Contains(q, "updateProjectV2Field("):
						renamedDefault = input["name"].(string)
						return map[string]any{"updateProjectV2Field": map[string]any{"projectV2Field": Field{ID: "default-status", Name: renamedDefault, DataType: "SINGLE_SELECT"}}}
					case strings.Contains(q, "createProjectV2Field("):
						if input["name"] == "Status" {
							createdStatus = input["dataType"] == fieldType
							return map[string]any{"createProjectV2Field": map[string]any{"projectV2Field": Field{ID: "source-status", Name: "Status", DataType: fieldType}}}
						}
						return map[string]any{"createProjectV2Field": map[string]any{"projectV2Field": Field{ID: "target-" + input["name"].(string), Name: input["name"].(string), DataType: input["dataType"].(string)}}}
					case strings.Contains(q, "updateProjectV2ItemFieldValue("):
						if input["fieldId"] == "source-status" {
							statusValueFieldID = input["fieldId"].(string)
							value := input["value"].(map[string]any)
							if fieldType == "TEXT" && value["text"] != "In progress" {
								t.Errorf("status text was not restored: %v", value)
							}
							if fieldType == "NUMBER" && value["number"] != 2.0 {
								t.Errorf("status number was not restored: %v", value)
							}
						}
						return map[string]any{"updateProjectV2ItemFieldValue": map[string]any{"projectV2Item": map[string]string{"id": "target-item"}}}
					case strings.Contains(q, "addProjectV2DraftIssue("):
						return map[string]any{"addProjectV2DraftIssue": map[string]any{"projectItem": map[string]string{"id": "target-item"}}}
					case strings.Contains(q, "updateProjectV2("):
						return map[string]any{"updateProjectV2": map[string]any{"projectV2": map[string]string{"id": "target"}}}
					case strings.Contains(q, "archiveProjectV2Item("):
						return map[string]any{"archiveProjectV2Item": map[string]any{"item": map[string]string{"id": "target-item"}}}
					default:
						t.Fatalf("unexpected mutation: %s", q)
					}
				}
				if strings.Contains(q, "owner:organization") {
					return map[string]any{"owner": map[string]string{"id": "org"}}
				}
				return map[string]any{"node": map[string]any{"fields": map[string]any{"nodes": []Field{{ID: "default-status", Name: "Status", DataType: "SINGLE_SELECT"}}}}}
			})
			if err := Import(context.Background(), c, a, ImportConfig{Owner: "target-org", OwnerType: "organization", Apply: true}, &bytes.Buffer{}); err != nil {
				t.Fatal(err)
			}
			if renamedDefault == "" || renamedDefault == "Status" || renamedDefault == "Status (default)" {
				t.Fatalf("generated Status field was not renamed: %q", renamedDefault)
			}
			if !createdStatus {
				t.Fatal("source Status field was not recreated with its original type")
			}
			if statusValueFieldID != "source-status" {
				t.Fatalf("Status value used field %q, want recreated source field", statusValueFieldID)
			}
		})
	}
}

func TestMissingMappingPreventsMutation(t *testing.T) {
	a := fixture()
	a.Project.Items[0].Content = &Content{Type: "Issue", URL: "https://source.example/org/repo/issues/42"}
	c := testClient(t, func(q string, v map[string]any) any {
		if strings.HasPrefix(q, "mutation") {
			t.Fatal("mutated before mapping preflight")
		}
		return map[string]any{"owner": map[string]string{"id": "org"}}
	})
	err := Import(context.Background(), c, a, ImportConfig{Owner: "dest", OwnerType: "organization", Apply: true}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "missing items mapping") {
		t.Fatalf("got %v", err)
	}
}

func TestMappedIssueAndDraftAssigneePreflight(t *testing.T) {
	a := fixture()
	a.Project.Items[0].Content.Assignees.Nodes = append(a.Project.Items[0].Content.Assignees.Nodes, struct {
		Login string `json:"login"`
	}{Login: "old-user"})
	a.Project.Items = append(a.Project.Items, Item{ID: "source-issue", Content: &Content{Type: "Issue", URL: "https://source.example/old/repo/issues/9"}})
	reads := map[string]bool{}
	c := testClient(t, func(q string, v map[string]any) any {
		if strings.HasPrefix(q, "mutation") {
			t.Fatal("dry run wrote data")
		}
		switch {
		case strings.Contains(q, "owner:organization"):
			return map[string]any{"owner": map[string]string{"id": "org"}}
		case strings.Contains(q, "user(login"):
			reads["user"] = true
			if v["login"] != "new-user" {
				t.Error("did not use user mapping")
			}
			return map[string]any{"user": map[string]string{"id": "target-user"}}
		default:
			reads["issue"] = true
			if v["owner"] != "new-org" || v["repo"] != "new-repo" || v["number"] != float64(27) {
				t.Errorf("did not use explicit issue mapping: %v", v)
			}
			return map[string]any{"repository": map[string]any{"issueOrPullRequest": map[string]string{"id": "target-issue", "__typename": "Issue"}}}
		}
	})
	cfg := ImportConfig{Owner: "dest", OwnerType: "organization", Mapping: Mapping{
		Items: map[string]string{"https://source.example/old/repo/issues/9": "new-org/new-repo#27"},
		Users: map[string]string{"old-user": "new-user"},
	}}
	if err := Import(context.Background(), c, a, cfg, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if !reads["user"] || !reads["issue"] {
		t.Fatalf("preflight missed references: %v", reads)
	}
}

func TestMutationFailureStopsAtPartialProject(t *testing.T) {
	mutations := 0
	c := testClient(t, func(q string, v map[string]any) any {
		if !strings.HasPrefix(q, "mutation") {
			return map[string]any{"owner": map[string]string{"id": "org"}}
		}
		mutations++
		if mutations == 1 {
			return map[string]any{"createProjectV2": map[string]any{"projectV2": map[string]string{"id": "target", "url": "https://example.com/projects/partial"}}}
		}
		return nil
	})
	var out bytes.Buffer
	err := Import(context.Background(), c, fixture(), ImportConfig{Owner: "dest", OwnerType: "organization", Apply: true}, &out)
	if err == nil || mutations != 2 || !strings.Contains(out.String(), "https://example.com/projects/partial") {
		t.Fatalf("unsafe partial migration handling: calls=%d err=%v log=%s", mutations, err, out.String())
	}
}

type writerFunc func([]byte) (int, error)

func (fn writerFunc) Write(p []byte) (int, error) {
	return fn(p)
}

func TestRecoveryOutputFailureStopsMutations(t *testing.T) {
	for _, partial := range []bool{false, true} {
		t.Run(fmt.Sprint(partial), func(t *testing.T) {
			mutations := 0
			c := testClient(t, func(q string, v map[string]any) any {
				if !strings.HasPrefix(q, "mutation") {
					return map[string]any{"owner": map[string]string{"id": "org"}}
				}
				mutations++
				if !strings.Contains(q, "createProjectV2(") {
					t.Error("mutated after recovery output failure")
					return nil
				}
				return map[string]any{"createProjectV2": map[string]any{"projectV2": map[string]string{"id": "partial-id", "url": "https://example.com/projects/partial"}}}
			})
			writeErr := errors.New("output unavailable")
			out := writerFunc(func(p []byte) (int, error) {
				if bytes.HasPrefix(p, []byte("Created project:")) {
					if partial {
						return 12, writeErr
					}
					return 0, writeErr
				}
				return io.Discard.Write(p)
			})
			err := Import(context.Background(), c, fixture(), ImportConfig{Owner: "dest", OwnerType: "organization", Apply: true}, out)
			if !errors.Is(err, writeErr) || mutations != 1 {
				t.Fatalf("unsafe output failure handling: mutations=%d err=%v", mutations, err)
			}
			for _, detail := range []string{"https://example.com/projects/partial", "partial-id", "inspect this partial project before retrying"} {
				if !strings.Contains(err.Error(), detail) {
					t.Errorf("error omitted recovery detail %q: %v", detail, err)
				}
			}
		})
	}
}

func TestDuplicateResolvedTargetsPreventMutation(t *testing.T) {
	a := fixture()
	a.Project.Items = []Item{
		{ID: "one", Content: &Content{Type: "Issue", URL: "https://source.example/a/issues/1"}},
		{ID: "two", Content: &Content{Type: "Issue", URL: "https://source.example/b/issues/2"}},
	}
	c := testClient(t, func(q string, v map[string]any) any {
		if strings.HasPrefix(q, "mutation") {
			t.Fatal("duplicate target must fail preflight")
		}
		if strings.Contains(q, "owner:organization") {
			return map[string]any{"owner": map[string]string{"id": "org"}}
		}
		return map[string]any{"repository": map[string]any{"issueOrPullRequest": map[string]string{"id": "same-target", "__typename": "Issue"}}}
	})
	mapping := Mapping{Items: map[string]string{
		"https://source.example/a/issues/1": "org/repo#1",
		"https://source.example/b/issues/2": "ORG/REPO#1",
	}}
	err := Import(context.Background(), c, a, ImportConfig{Owner: "dest", OwnerType: "organization", Mapping: mapping, Apply: true}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "multiple source items resolve") {
		t.Fatalf("got %v", err)
	}
}

func TestUnsupportedFieldsRequireAcknowledgement(t *testing.T) {
	a := fixture()
	a.Project.Fields = append(a.Project.Fields, Field{ID: "iteration", Name: "Sprint", DataType: "ITERATION"})
	c := testClient(t, func(string, map[string]any) any {
		t.Fatal("should fail before API calls")
		return nil
	})
	err := Import(context.Background(), c, a, ImportConfig{Owner: "dest", OwnerType: "organization", Apply: true}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "--allow-lossy") {
		t.Fatalf("got %v", err)
	}
}

func TestArchiveValidation(t *testing.T) {
	cases := map[string]func(*Archive){
		"unknown option":  func(a *Archive) { a.Project.Items[0].FieldValues.Nodes[1].Name = "Missing" },
		"invalid date":    func(a *Archive) { a.Project.Items[0].FieldValues.Nodes[2].Date = "not-a-date" },
		"missing number":  func(a *Archive) { a.Project.Items[0].FieldValues.Nodes[0].Number = nil },
		"duplicate field": func(a *Archive) { a.Project.Fields = append(a.Project.Fields, a.Project.Fields[0]) },
		"missing field reference": func(a *Archive) {
			a.Project.Items[0].FieldValues.Nodes[0].Field = Field{}
		},
		"incomplete values": func(a *Archive) {
			a.Project.Items[0].FieldValues.PageInfo.HasNextPage = true
		},
	}
	for name, modify := range cases {
		t.Run(name, func(t *testing.T) {
			a := fixture()
			modify(&a)
			if _, err := validate(a); err == nil {
				t.Fatal("accepted invalid archive")
			}
		})
	}
	if _, err := Read(strings.NewReader(`{"version":1,"project":{"title":"Hi"}} {}`)); err == nil {
		t.Error("accepted trailing JSON")
	}
}

func TestExportRejectsEmptyFirstFieldValuesCursor(t *testing.T) {
	for _, cursor := range []string{"", "   "} {
		t.Run(fmt.Sprintf("%q", cursor), func(t *testing.T) {
			valuesCalls := 0
			c := testClient(t, func(q string, v map[string]any) any {
				switch {
				case strings.Contains(q, "owner:organization"):
					return map[string]any{"owner": map[string]any{"projectV2": map[string]string{"id": "project", "title": "Plan"}}}
				case strings.Contains(q, "fields(first:"):
					return map[string]any{"node": map[string]any{"fields": map[string]any{"nodes": []Field{}, "pageInfo": PageInfo{}}}}
				case strings.Contains(q, "items(first:"):
					item := Item{ID: "item", Content: &Content{Type: "DraftIssue", Title: "Draft"}}
					item.FieldValues.Nodes = []Value{{Type: "ProjectV2ItemFieldTextValue", Text: "first", Field: Field{ID: "field"}}}
					item.FieldValues.PageInfo = PageInfo{HasNextPage: true, EndCursor: cursor}
					return map[string]any{"node": map[string]any{"items": map[string]any{"nodes": []Item{item}, "pageInfo": PageInfo{}}}}
				default:
					valuesCalls++
					return map[string]any{"node": map[string]any{"fieldValues": map[string]any{"nodes": []Value{}, "pageInfo": PageInfo{}}}}
				}
			})
			_, err := Export(context.Background(), c, "org", "organization", 1)
			if err == nil || !strings.Contains(err.Error(), "invalid pagination cursor") {
				t.Fatalf("got %v", err)
			}
			if valuesCalls != 0 {
				t.Fatalf("fetched field values with invalid first-page cursor %d times", valuesCalls)
			}
		})
	}
}

func TestExportPaginatesItemsFieldsAndValues(t *testing.T) {
	calls := map[string]int{}
	c := testClient(t, func(q string, v map[string]any) any {
		switch {
		case strings.Contains(q, "owner:organization"):
			return map[string]any{"owner": map[string]any{"projectV2": map[string]string{"id": "project", "title": "Plan"}}}
		case strings.Contains(q, "fields(first:"):
			if strings.Count(q, "{") != strings.Count(q, "}") {
				t.Errorf("fields query has unbalanced braces: %s", q)
			}
			calls["fields"]++
			page := calls["fields"]
			return map[string]any{"node": map[string]any{"fields": map[string]any{"nodes": []Field{{ID: fmt.Sprint(page), Name: fmt.Sprint(page), DataType: "TEXT"}}, "pageInfo": PageInfo{HasNextPage: page == 1, EndCursor: "field2"}}}}
		case strings.Contains(q, "items(first:"):
			if !strings.Contains(q, "archivedStates:[ARCHIVED,NOT_ARCHIVED]") {
				t.Error("export must explicitly include archived items")
			}
			if !strings.Contains(q, "fieldValues(first:100)") {
				t.Error("items query must include the first field-values page")
			}
			calls["items"]++
			page := calls["items"]
			item := Item{ID: fmt.Sprint(page), Content: &Content{Type: "DraftIssue", Title: "Draft"}}
			item.FieldValues.Nodes = []Value{{Type: "ProjectV2ItemFieldTextValue", Text: "first", Field: Field{ID: "1"}}}
			item.FieldValues.PageInfo = PageInfo{HasNextPage: page == 1, EndCursor: "value2"}
			return map[string]any{"node": map[string]any{"items": map[string]any{"nodes": []Item{item}, "pageInfo": PageInfo{HasNextPage: page == 1, EndCursor: "item2"}}}}
		default:
			if !strings.Contains(q, "... on ProjectV2Item { fieldValues(first:100,after:$cursor)") || strings.Count(q, "{") != strings.Count(q, "}") {
				t.Errorf("invalid field-values continuation query: %s", q)
			}
			key := "values-" + v["id"].(string)
			if v["id"].(string) != "1" {
				t.Errorf("unexpected extra field-values fetch for item %v", v["id"])
			}
			if v["cursor"] != "value2" {
				t.Errorf("must continue from the first-page cursor: %v", v)
			}
			calls[key]++
			return map[string]any{"node": map[string]any{"fieldValues": map[string]any{"nodes": []Value{{Type: "ProjectV2ItemFieldTextValue", Text: "second", Field: Field{ID: "1"}}}, "pageInfo": PageInfo{HasNextPage: false, EndCursor: ""}}}}
		}
	})
	a, err := Export(context.Background(), c, "org", "organization", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Project.Fields) != 2 || len(a.Project.Items) != 2 || len(a.Project.Items[0].FieldValues.Nodes) != 2 || len(a.Project.Items[1].FieldValues.Nodes) != 1 {
		t.Fatalf("pagination incomplete: %+v", a)
	}
	if calls["fields"] != 2 || calls["items"] != 2 || calls["values-1"] != 1 || calls["values-2"] != 0 {
		t.Fatalf("unexpected pagination: %v", calls)
	}
}
