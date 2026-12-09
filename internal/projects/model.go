// Package projects exports and imports organization and user Projects v2.
package projects

import (
	"encoding/json"
	"fmt"
	"io"
)

type PageInfo struct {
	HasNextPage bool   `json:"hasNextPage"`
	EndCursor   string `json:"endCursor"`
}

type Option struct {
	ID          string `json:"id,omitempty"`
	Name        string `json:"name"`
	Color       string `json:"color"`
	Description string `json:"description"`
}

type Field struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	DataType     string   `json:"dataType"`
	IsIssueField bool     `json:"isIssueField,omitempty"`
	Options      []Option `json:"options,omitempty"`
}

type Value struct {
	Type   string   `json:"__typename"`
	Text   string   `json:"text,omitempty"`
	Number *float64 `json:"number,omitempty"`
	Date   string   `json:"date,omitempty"`
	Name   string   `json:"name,omitempty"`
	Field  Field    `json:"field"`
}

type Content struct {
	Type      string `json:"__typename"`
	Title     string `json:"title"`
	Body      string `json:"body"`
	URL       string `json:"url,omitempty"`
	Assignees struct {
		Nodes []struct {
			Login string `json:"login"`
		} `json:"nodes"`
		PageInfo PageInfo `json:"pageInfo"`
	} `json:"assignees"`
}

type Item struct {
	ID          string   `json:"id"`
	IsArchived  bool     `json:"isArchived"`
	Content     *Content `json:"content"`
	FieldValues struct {
		Nodes    []Value  `json:"nodes"`
		PageInfo PageInfo `json:"pageInfo"`
	} `json:"fieldValues"`
}

type Project struct {
	ID               string  `json:"id"`
	Title            string  `json:"title"`
	URL              string  `json:"url"`
	ShortDescription string  `json:"shortDescription"`
	Readme           string  `json:"readme"`
	Closed           bool    `json:"closed"`
	Fields           []Field `json:"fields"`
	Items            []Item  `json:"items"`
}

type Archive struct {
	Version  int      `json:"version"`
	Project  Project  `json:"project"`
	Warnings []string `json:"warnings,omitempty"`
}

// Mapping deliberately requires explicit issue/PR references: numbers are not
// assumed stable across repository migrations.
type Mapping struct {
	Items map[string]string `json:"items"`
	Users map[string]string `json:"users"`
}

func Read(r io.Reader) (Archive, error) {
	var a Archive
	d := json.NewDecoder(r)
	d.DisallowUnknownFields()
	if err := d.Decode(&a); err != nil {
		return a, fmt.Errorf("invalid project archive: %w", err)
	}
	if err := eof(d); err != nil {
		return a, err
	}
	if a.Version != 1 || a.Project.Title == "" {
		return a, fmt.Errorf("expected version 1 archive with a nonempty project title")
	}
	return a, nil
}

func ReadMapping(r io.Reader) (Mapping, error) {
	var m Mapping
	d := json.NewDecoder(r)
	d.DisallowUnknownFields()
	if err := d.Decode(&m); err != nil {
		return m, fmt.Errorf("invalid mapping: %w", err)
	}
	return m, eof(d)
}

func eof(d *json.Decoder) error {
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return fmt.Errorf("expected one JSON object")
	}
	return nil
}

func supported(t string) bool {
	return t == "TEXT" || t == "NUMBER" || t == "DATE" || t == "SINGLE_SELECT"
}

func supportedField(f Field) bool {
	return supported(f.DataType) && !f.IsIssueField
}

func system(t string) bool {
	switch t {
	case "TITLE", "ASSIGNEES", "LABELS", "REPOSITORY", "MILESTONE", "LINKED_PULL_REQUESTS", "REVIEWERS", "TRACKS", "TRACKED_BY", "ISSUE_TYPE", "PARENT_ISSUE", "SUB_ISSUES_PROGRESS":
		return true
	}
	return false
}
