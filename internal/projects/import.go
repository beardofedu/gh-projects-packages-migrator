package projects

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"time"

	"github.com/beardofedu/gh-projects-packages-migrator/internal/github"
)

type ImportConfig struct {
	Owner      string
	OwnerType  string
	Mapping    Mapping
	Apply      bool
	AllowLossy bool
}

type mutationResult struct {
	ProjectV2 struct {
		ID  string `json:"id"`
		URL string `json:"url"`
	} `json:"projectV2"`
	ProjectV2Field Field `json:"projectV2Field"`
	Item           struct {
		ID string `json:"id"`
	} `json:"item"`
	ProjectItem struct {
		ID string `json:"id"`
	} `json:"projectItem"`
}

func mutate(ctx context.Context, c *github.Client, name, selection string, input map[string]any) (mutationResult, error) {
	var r map[string]json.RawMessage
	q := `mutation($input:` + stringUpperFirst(name) + `Input!) { ` + name + `(input:$input) { ` + selection + ` } }`
	if err := c.Do(ctx, q, map[string]any{"input": input}, &r); err != nil {
		return mutationResult{}, fmt.Errorf("%s: %w", name, err)
	}
	var result mutationResult
	if err := json.Unmarshal(r[name], &result); err != nil {
		return result, fmt.Errorf("%s returned an invalid payload: %w", name, err)
	}
	return result, nil
}

func stringUpperFirst(s string) string {
	return string(s[0]-'a'+'A') + s[1:]
}

func Import(ctx context.Context, c *github.Client, a Archive, cfg ImportConfig, out io.Writer) error {
	if err := OwnerKind(cfg.OwnerType); err != nil {
		return err
	}
	if cfg.Owner == "" {
		return fmt.Errorf("target owner is required")
	}
	warnings, err := validate(a)
	if err != nil {
		return err
	}
	for _, w := range warnings {
		fmt.Fprintf(out, "WARNING: %s\n", w)
	}
	fmt.Fprintln(out, "NOTE: views, workflows, permissions, history, and repository settings are not copied; the new project is private.")
	if len(warnings) > 0 && !cfg.AllowLossy {
		return fmt.Errorf("archive contains non-restorable data; review warnings and use --allow-lossy to acknowledge")
	}
	var owner struct {
		Owner *struct {
			ID string `json:"id"`
		} `json:"owner"`
	}
	if err := c.Do(ctx, `query($owner:String!) { owner:`+cfg.OwnerType+`(login:$owner) { id } }`, map[string]any{"owner": cfg.Owner}, &owner); err != nil {
		return err
	}
	if owner.Owner == nil || owner.Owner.ID == "" {
		return fmt.Errorf("target owner not found or inaccessible")
	}
	contentIDs := map[string]string{}
	userIDs := map[string]string{}
	targets := map[string]bool{}
	for _, item := range a.Project.Items {
		if item.Content == nil {
			continue
		}
		content := item.Content
		if content.Type == "DraftIssue" {
			for _, user := range content.Assignees.Nodes {
				if _, exists := userIDs[user.Login]; exists {
					continue
				}
				target := cfg.Mapping.Users[user.Login]
				if target == "" {
					return fmt.Errorf("missing users mapping for draft assignee %q", user.Login)
				}
				var r struct {
					User *struct{ ID string } `json:"user"`
				}
				if err := c.Do(ctx, `query($login:String!) { user(login:$login) { id } }`, map[string]any{"login": target}, &r); err != nil {
					return err
				}
				if r.User == nil || r.User.ID == "" {
					return fmt.Errorf("mapped user %q not found", target)
				}
				userIDs[user.Login] = r.User.ID
			}
			continue
		}
		target := cfg.Mapping.Items[content.URL]
		if target == "" {
			return fmt.Errorf("missing items mapping for %s", content.URL)
		}
		id, err := resolveItem(ctx, c, target, content.Type)
		if err != nil {
			return err
		}
		if targets[id] {
			return fmt.Errorf("multiple source items resolve to target %q", target)
		}
		targets[id] = true
		contentIDs[item.ID] = id
	}
	fmt.Fprintf(out, "Plan: create private project %q under %s; %d fields, %d items.\n", a.Project.Title, cfg.Owner, len(a.Project.Fields), len(a.Project.Items))
	if !cfg.Apply {
		fmt.Fprintln(out, "Dry run: no changes made. Use --apply to create a new project.")
		return nil
	}
	created, err := mutate(ctx, c, "createProjectV2", "projectV2 { id url }", map[string]any{"ownerId": owner.Owner.ID, "title": a.Project.Title})
	if err != nil {
		return err
	}
	id := created.ProjectV2.ID
	if id == "" {
		return fmt.Errorf("createProjectV2 returned no project ID; inspect target before retrying")
	}
	if _, err := fmt.Fprintf(out, "Created project: %s (ID %s). On failure inspect this partial project before retrying.\n", created.ProjectV2.URL, id); err != nil {
		return fmt.Errorf("write recovery details for created project %s (ID %s): %w; inspect this partial project before retrying", created.ProjectV2.URL, id, err)
	}
	if _, err := mutate(ctx, c, "updateProjectV2", "projectV2 { id }", map[string]any{
		"projectId": id, "readme": a.Project.Readme, "shortDescription": a.Project.ShortDescription, "public": false,
	}); err != nil {
		return err
	}
	targetFields, err := fields(ctx, c, id)
	if err != nil {
		return err
	}
	byName := map[string]Field{}
	for _, f := range targetFields {
		byName[f.Name] = f
	}
	sourceFieldNames := map[string]bool{}
	for _, f := range a.Project.Fields {
		sourceFieldNames[f.Name] = true
	}
	fieldIDs := map[string]Field{}
	for _, f := range a.Project.Fields {
		if !supportedField(f) {
			continue
		}
		dest, exists := byName[f.Name]
		options := make([]map[string]string, 0, len(f.Options))
		for _, option := range f.Options {
			options = append(options, map[string]string{"name": option.Name, "color": option.Color, "description": option.Description})
		}
		if exists {
			if dest.DataType != f.DataType {
				if f.Name != "Status" || dest.DataType != "SINGLE_SELECT" || f.DataType == "SINGLE_SELECT" || dest.IsIssueField {
					return fmt.Errorf("target default field %q has incompatible type", f.Name)
				}
				renamed := "Status (default)"
				for suffix := 2; ; suffix++ {
					_, targetCollision := byName[renamed]
					if !targetCollision && !sourceFieldNames[renamed] {
						break
					}
					renamed = fmt.Sprintf("Status (default %d)", suffix)
				}
				result, err := mutate(ctx, c, "updateProjectV2Field", "projectV2Field { "+fieldFragment+" }", map[string]any{"fieldId": dest.ID, "name": renamed})
				if err != nil {
					return err
				}
				dest = result.ProjectV2Field
				if dest.ID == "" {
					return fmt.Errorf("renaming generated Status field returned no ID")
				}
				delete(byName, f.Name)
				byName[dest.Name] = dest
				exists = false
			}
			if exists && f.DataType == "SINGLE_SELECT" {
				result, err := mutate(ctx, c, "updateProjectV2Field", "projectV2Field { "+fieldFragment+" }", map[string]any{"fieldId": dest.ID, "singleSelectOptions": options})
				if err != nil {
					return err
				}
				dest = result.ProjectV2Field
			}
		}
		if !exists {
			input := map[string]any{"projectId": id, "name": f.Name, "dataType": f.DataType}
			if f.DataType == "SINGLE_SELECT" {
				input["singleSelectOptions"] = options
			}
			result, err := mutate(ctx, c, "createProjectV2Field", "projectV2Field { "+fieldFragment+" }", input)
			if err != nil {
				return err
			}
			dest = result.ProjectV2Field
		}
		if dest.ID == "" {
			return fmt.Errorf("field %q returned no ID", f.Name)
		}
		fieldIDs[f.ID] = dest
	}
	for _, item := range a.Project.Items {
		if item.Content == nil {
			continue
		}
		var added mutationResult
		if item.Content.Type == "DraftIssue" {
			assignees := []string{}
			seen := map[string]bool{}
			for _, user := range item.Content.Assignees.Nodes {
				userID := userIDs[user.Login]
				if !seen[userID] {
					assignees = append(assignees, userID)
					seen[userID] = true
				}
			}
			added, err = mutate(ctx, c, "addProjectV2DraftIssue", "projectItem { id }", map[string]any{
				"projectId": id, "title": item.Content.Title, "body": item.Content.Body, "assigneeIds": assignees,
			})
			added.Item.ID = added.ProjectItem.ID
		} else {
			added, err = mutate(ctx, c, "addProjectV2ItemById", "item { id }", map[string]any{"projectId": id, "contentId": contentIDs[item.ID]})
		}
		if err != nil {
			return err
		}
		if added.Item.ID == "" {
			return fmt.Errorf("adding item %q returned no ID", item.Content.Title)
		}
		for _, value := range item.FieldValues.Nodes {
			field, ok := fieldIDs[value.Field.ID]
			if !ok {
				continue
			}
			v := map[string]any{}
			switch value.Type {
			case "ProjectV2ItemFieldTextValue":
				v["text"] = value.Text
			case "ProjectV2ItemFieldNumberValue":
				v["number"] = value.Number
			case "ProjectV2ItemFieldDateValue":
				v["date"] = value.Date
			case "ProjectV2ItemFieldSingleSelectValue":
				for _, opt := range field.Options {
					if opt.Name == value.Name {
						v["singleSelectOptionId"] = opt.ID
					}
				}
				if v["singleSelectOptionId"] == nil {
					return fmt.Errorf("target option %q not found for %q", value.Name, field.Name)
				}
			default:
				return fmt.Errorf("unsupported value type %q", value.Type)
			}
			if _, err := mutate(ctx, c, "updateProjectV2ItemFieldValue", "projectV2Item { id }", map[string]any{"projectId": id, "itemId": added.Item.ID, "fieldId": field.ID, "value": v}); err != nil {
				return err
			}
		}
		if item.IsArchived {
			if _, err := mutate(ctx, c, "archiveProjectV2Item", "item { id }", map[string]any{"projectId": id, "itemId": added.Item.ID}); err != nil {
				return err
			}
		}
		fmt.Fprintf(out, "Copied item %q\n", item.Content.Title)
	}
	if a.Project.Closed {
		if _, err := mutate(ctx, c, "updateProjectV2", "projectV2 { id }", map[string]any{"projectId": id, "closed": true}); err != nil {
			return err
		}
	}
	fmt.Fprintf(out, "Completed project: %s\n", created.ProjectV2.URL)
	return nil
}

var itemRef = regexp.MustCompile(`^([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+)#([1-9][0-9]*)$`)

func resolveItem(ctx context.Context, c *github.Client, ref, expected string) (string, error) {
	parts := itemRef.FindStringSubmatch(ref)
	if parts == nil {
		return "", fmt.Errorf("invalid item mapping %q; expected owner/repository#number", ref)
	}
	n, err := strconv.Atoi(parts[3])
	if err != nil || n > 2147483647 {
		return "", fmt.Errorf("invalid issue/PR number in %q", ref)
	}
	var r struct {
		Repository *struct {
			Item *struct {
				ID   string `json:"id"`
				Type string `json:"__typename"`
			} `json:"issueOrPullRequest"`
		} `json:"repository"`
	}
	q := `query($owner:String!,$repo:String!,$number:Int!) { repository(owner:$owner,name:$repo) { issueOrPullRequest(number:$number) { __typename ... on Issue { id } ... on PullRequest { id } } } }`
	if err := c.Do(ctx, q, map[string]any{"owner": parts[1], "repo": parts[2], "number": n}, &r); err != nil {
		return "", err
	}
	if r.Repository == nil || r.Repository.Item == nil || r.Repository.Item.ID == "" || r.Repository.Item.Type != expected {
		return "", fmt.Errorf("mapped %s %q not found, inaccessible, or wrong content type", expected, ref)
	}
	return r.Repository.Item.ID, nil
}

func validate(a Archive) ([]string, error) {
	if a.Version != 1 || a.Project.Title == "" {
		return nil, fmt.Errorf("expected version 1 archive with nonempty title")
	}
	warnings := append([]string(nil), a.Warnings...)
	byID, names := map[string]Field{}, map[string]bool{}
	for _, f := range a.Project.Fields {
		if f.ID == "" || f.Name == "" || names[f.Name] || byID[f.ID].ID != "" {
			return nil, fmt.Errorf("archive has empty or duplicate field ID/name")
		}
		names[f.Name], byID[f.ID] = true, f
		if (!supportedField(f) && !system(f.DataType)) || f.IsIssueField {
			warnings = append(warnings, fmt.Sprintf("field %q (%s) will be omitted", f.Name, f.DataType))
		}
		options := map[string]bool{}
		for _, o := range f.Options {
			if o.Name == "" || options[o.Name] {
				return nil, fmt.Errorf("empty or duplicate option in field %q", f.Name)
			}
			options[o.Name] = true
			switch o.Color {
			case "GRAY", "BLUE", "GREEN", "YELLOW", "ORANGE", "RED", "PINK", "PURPLE":
			default:
				return nil, fmt.Errorf("invalid option color in field %q", f.Name)
			}
		}
	}
	ids := map[string]bool{}
	for _, item := range a.Project.Items {
		if item.ID == "" || ids[item.ID] {
			return nil, fmt.Errorf("archive has empty or duplicate item ID")
		}
		ids[item.ID] = true
		if item.Content == nil {
			warnings = append(warnings, "redacted item "+item.ID+" will be omitted")
			continue
		}
		switch item.Content.Type {
		case "Issue", "PullRequest":
			if item.Content.URL == "" {
				return nil, fmt.Errorf("issue/PR has no source URL")
			}
		case "DraftIssue":
			if item.Content.Title == "" || item.Content.Assignees.PageInfo.HasNextPage {
				return nil, fmt.Errorf("draft has no title or incomplete assignees")
			}
		default:
			return nil, fmt.Errorf("unsupported content type %q", item.Content.Type)
		}
		if item.FieldValues.PageInfo.HasNextPage {
			return nil, fmt.Errorf("item %q has incomplete field values", item.ID)
		}
		valueFields := map[string]bool{}
		for _, v := range item.FieldValues.Nodes {
			f, ok := byID[v.Field.ID]
			if !ok {
				// Repository-backed and unsupported value types have no exported
				// field reference and are restored through existing issue/PR links.
				if v.Field.ID != "" {
					return nil, fmt.Errorf("value references unknown field %q", v.Field.ID)
				}
				switch v.Type {
				case "ProjectV2ItemFieldTextValue", "ProjectV2ItemFieldNumberValue", "ProjectV2ItemFieldDateValue", "ProjectV2ItemFieldSingleSelectValue":
					return nil, fmt.Errorf("value %q is missing its field reference", v.Type)
				}
				continue
			}
			if valueFields[f.ID] {
				return nil, fmt.Errorf("duplicate value for field %q", f.Name)
			}
			valueFields[f.ID] = true
			if !supportedField(f) {
				continue
			}
			expected := map[string]string{"TEXT": "ProjectV2ItemFieldTextValue", "NUMBER": "ProjectV2ItemFieldNumberValue", "DATE": "ProjectV2ItemFieldDateValue", "SINGLE_SELECT": "ProjectV2ItemFieldSingleSelectValue"}[f.DataType]
			if v.Type != expected {
				return nil, fmt.Errorf("invalid value type for %q", f.Name)
			}
			if f.DataType == "NUMBER" && v.Number == nil {
				return nil, fmt.Errorf("missing number for %q", f.Name)
			}
			if f.DataType == "DATE" {
				if _, err := time.Parse("2006-01-02", v.Date); err != nil {
					return nil, fmt.Errorf("invalid date for %q", f.Name)
				}
			}
			if f.DataType == "SINGLE_SELECT" {
				found := false
				for _, o := range f.Options {
					found = found || o.Name == v.Name
				}
				if !found {
					return nil, fmt.Errorf("unknown option %q for %q", v.Name, f.Name)
				}
			}
		}
	}
	return warnings, nil
}
