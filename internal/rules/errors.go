package rules

import (
	"fmt"
	"strconv"
	"strings"
)

// FieldError is one validation failure. Path is an RFC 6901 JSON Pointer
// into the submitted document, e.g. /rules/3/pattern/1/select/all/0.
type FieldError struct {
	Path    string `json:"path"`
	Reason  string `json:"reason"`
	Allowed string `json:"allowed,omitempty"` // allowed value or format, if useful
}

// DottedPath renders Path as rules[3].pattern[1].select.all[0].
func (e FieldError) DottedPath() string {
	if e.Path == "" {
		return ""
	}
	var b strings.Builder
	for _, seg := range strings.Split(e.Path[1:], "/") {
		seg = strings.ReplaceAll(strings.ReplaceAll(seg, "~1", "/"), "~0", "~")
		if _, err := strconv.Atoi(seg); err == nil {
			b.WriteString("[" + seg + "]")
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('.')
		}
		b.WriteString(seg)
	}
	return b.String()
}

func (e FieldError) String() string {
	s := e.Path + ": " + e.Reason
	if e.Allowed != "" {
		s += " (allowed: " + e.Allowed + ")"
	}
	return s
}

// ValidationError lists independent validation failures of a well-formed
// document, in document order then field order, capped at MaxErrors.
// Truncated is set when at least one further error was not recorded.
type ValidationError struct {
	Errors    []FieldError `json:"errors"`
	Truncated bool         `json:"errors_truncated"`
}

func (e *ValidationError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "rule set invalid: %d error(s)", len(e.Errors))
	if e.Truncated {
		b.WriteString(" (more not shown)")
	}
	for i, fe := range e.Errors {
		if i == 3 {
			b.WriteString("; …")
			break
		}
		b.WriteString("; " + fe.String())
	}
	return b.String()
}

// errs collects FieldErrors up to MaxErrors.
type errs struct {
	list      []FieldError
	truncated bool
}

func (c *errs) add(path, reason, allowed string) {
	if len(c.list) >= MaxErrors {
		c.truncated = true
		return
	}
	c.list = append(c.list, FieldError{Path: path, Reason: reason, Allowed: allowed})
}

func (c *errs) n() int { return len(c.list) }

func (c *errs) err() error {
	if len(c.list) == 0 {
		return nil
	}
	return &ValidationError{Errors: c.list, Truncated: c.truncated}
}

// ptr appends one JSON Pointer segment.
func ptr(p, seg string) string {
	if strings.ContainsAny(seg, "~/") {
		seg = strings.ReplaceAll(strings.ReplaceAll(seg, "~", "~0"), "/", "~1")
	}
	return p + "/" + seg
}

func ptrIdx(p string, i int) string { return p + "/" + strconv.Itoa(i) }
