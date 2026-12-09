package projects

import (
	"context"
	"fmt"
	"strings"

	"github.com/beardofedu/gh-projects-packages-migrator/internal/github"
)

const fieldFragment = `... on ProjectV2FieldCommon { id name dataType isIssueField }
... on ProjectV2SingleSelectField { options { id name color description } }`

const valueFragment = `__typename
... on ProjectV2ItemFieldTextValue { text field { ... on ProjectV2FieldCommon { id name dataType } } }
... on ProjectV2ItemFieldNumberValue { number field { ... on ProjectV2FieldCommon { id name dataType } } }
... on ProjectV2ItemFieldDateValue { date field { ... on ProjectV2FieldCommon { id name dataType } } }
... on ProjectV2ItemFieldSingleSelectValue { name field { ... on ProjectV2FieldCommon { id name dataType } } }`

const contentFragment = `__typename
... on DraftIssue { title body assignees(first:100) { nodes { login } pageInfo { hasNextPage endCursor } } }
... on Issue { title body url }
... on PullRequest { title body url }`

func OwnerKind(kind string) error {
	if kind != "organization" && kind != "user" {
		return fmt.Errorf("owner type must be organization or user")
	}
	return nil
}

func Export(ctx context.Context, c *github.Client, owner, kind string, number int) (Archive, error) {
	a := Archive{Version: 1}
	if err := OwnerKind(kind); err != nil {
		return a, err
	}
	if owner == "" || number < 1 {
		return a, fmt.Errorf("owner and positive project number are required")
	}
	var result struct {
		Owner *struct {
			Project *Project `json:"projectV2"`
		} `json:"owner"`
	}
	query := `query($owner:String!,$number:Int!) { owner:` + kind + `(login:$owner) { projectV2(number:$number) { id title url shortDescription readme closed } } }`
	if err := c.Do(ctx, query, map[string]any{"owner": owner, "number": number}, &result); err != nil {
		return a, err
	}
	if result.Owner == nil || result.Owner.Project == nil {
		return a, fmt.Errorf("project not found or inaccessible")
	}
	a.Project = *result.Owner.Project
	fields, err := fields(ctx, c, a.Project.ID)
	if err != nil {
		return a, err
	}
	a.Project.Fields = fields
	for _, f := range fields {
		if (!supportedField(f) && !system(f.DataType)) || f.IsIssueField {
			a.Warnings = append(a.Warnings, fmt.Sprintf("field %q (%s) cannot be restored", f.Name, f.DataType))
		}
	}
	var cursor *string
	for {
		var r struct {
			Node struct {
				Items struct {
					Nodes    []Item   `json:"nodes"`
					PageInfo PageInfo `json:"pageInfo"`
				} `json:"items"`
			} `json:"node"`
		}
		q := `query($id:ID!,$cursor:String) { node(id:$id) { ... on ProjectV2 { items(first:50,after:$cursor,archivedStates:[ARCHIVED,NOT_ARCHIVED]) { nodes { id isArchived content { ` + contentFragment + ` } fieldValues(first:100) { nodes { ` + valueFragment + ` } pageInfo { hasNextPage endCursor } } } pageInfo { hasNextPage endCursor } } } } }`
		if err := c.Do(ctx, q, map[string]any{"id": a.Project.ID, "cursor": cursor}, &r); err != nil {
			return a, err
		}
		for _, item := range r.Node.Items.Nodes {
			if item.Content == nil || item.Content.Type == "" {
				a.Warnings = append(a.Warnings, "redacted item "+item.ID+" will be omitted")
			} else if item.Content.Assignees.PageInfo.HasNextPage {
				return a, fmt.Errorf("draft %q has more than 100 assignees; export refused to avoid truncation", item.Content.Title)
			}
			if item.FieldValues.PageInfo.HasNextPage {
				firstCursor := item.FieldValues.PageInfo.EndCursor
				var cursor *string
				if err := advance(&cursor, firstCursor); err != nil {
					return a, err
				}
				values, err := itemValuesAfter(ctx, c, item.ID, cursor)
				if err != nil {
					return a, err
				}
				item.FieldValues.Nodes = append(item.FieldValues.Nodes, values...)
			}
			item.FieldValues.PageInfo = PageInfo{}
			a.Project.Items = append(a.Project.Items, item)
		}
		if !r.Node.Items.PageInfo.HasNextPage {
			break
		}
		if err := advance(&cursor, r.Node.Items.PageInfo.EndCursor); err != nil {
			return a, err
		}
	}
	return a, nil
}

func fields(ctx context.Context, c *github.Client, id string) ([]Field, error) {
	var all []Field
	var cursor *string
	for {
		var r struct {
			Node struct {
				Fields struct {
					Nodes    []Field  `json:"nodes"`
					PageInfo PageInfo `json:"pageInfo"`
				} `json:"fields"`
			} `json:"node"`
		}
		q := `query($id:ID!,$cursor:String) { node(id:$id) { ... on ProjectV2 { fields(first:100,after:$cursor) { nodes { ` + fieldFragment + ` } pageInfo { hasNextPage endCursor } } } } }`
		if err := c.Do(ctx, q, map[string]any{"id": id, "cursor": cursor}, &r); err != nil {
			return nil, err
		}
		all = append(all, r.Node.Fields.Nodes...)
		if !r.Node.Fields.PageInfo.HasNextPage {
			return all, nil
		}
		if err := advance(&cursor, r.Node.Fields.PageInfo.EndCursor); err != nil {
			return nil, err
		}
	}
}

func itemValuesAfter(ctx context.Context, c *github.Client, id string, cursor *string) ([]Value, error) {
	var all []Value
	for {
		var r struct {
			Node struct {
				FieldValues struct {
					Nodes    []Value  `json:"nodes"`
					PageInfo PageInfo `json:"pageInfo"`
				} `json:"fieldValues"`
			} `json:"node"`
		}
		q := `query($id:ID!,$cursor:String) { node(id:$id) { ... on ProjectV2Item { fieldValues(first:100,after:$cursor) { nodes { ` + valueFragment + ` } pageInfo { hasNextPage endCursor } } } } }`
		if err := c.Do(ctx, q, map[string]any{"id": id, "cursor": cursor}, &r); err != nil {
			return nil, err
		}
		all = append(all, r.Node.FieldValues.Nodes...)
		if !r.Node.FieldValues.PageInfo.HasNextPage {
			return all, nil
		}
		if err := advance(&cursor, r.Node.FieldValues.PageInfo.EndCursor); err != nil {
			return nil, err
		}
	}
}

func advance(cursor **string, next string) error {
	if strings.TrimSpace(next) == "" || (*cursor != nil && **cursor == next) {
		return fmt.Errorf("GitHub returned an invalid pagination cursor")
	}
	*cursor = &next
	return nil
}
