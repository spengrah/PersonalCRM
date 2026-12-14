package mcp

import "github.com/google/uuid"

const (
	defaultPageSize = 10
	maxPageSize     = 25
	maxListText     = 2000
)

// PageInput is the paging part of a list tool's input. The schema refuses a
// limit below 1; Size gives the limit the tool applies. Cursor is opaque to
// the agent: it is a page's NextCursor, passed back unchanged.
type PageInput struct {
	Limit  int    `json:"limit,omitempty" jsonschema:"Items per page, 1 to 25; default 10."`
	Cursor string `json:"cursor,omitempty" jsonschema:"next_cursor from the previous page; omit for the first page."`
}

// Size is the number of items the page holds at most: 10 when no limit was
// given, and 25 when the limit exceeds 25 (spec "Pagination").
func (p PageInput) Size() int {
	switch {
	case p.Limit <= 0:
		return defaultPageSize
	case p.Limit > maxPageSize:
		return maxPageSize
	default:
		return p.Limit
	}
}

// Page is one page of a list tool's result. NextCursor is empty on the last
// page.
type Page[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor,omitempty"`
}

// Text is a text field of a list item, cut short when it is long.
type Text struct {
	Text      string `json:"text"`
	Truncated bool   `json:"truncated,omitempty"`
}

// ListText returns s whole when it holds at most 2,000 characters, and
// otherwise its first 2,000 characters with Truncated set (spec
// "Pagination").
func ListText(s string) Text {
	runes := 0
	for i := range s {
		if runes == maxListText {
			return Text{Text: s[:i], Truncated: true}
		}
		runes++
	}
	return Text{Text: s}
}

// SourceRef is the reference a row an MCP call writes carries to that call:
// mcp:<call id>. It is the only producer of the format.
func SourceRef(callID uuid.UUID) string {
	return "mcp:" + callID.String()
}
