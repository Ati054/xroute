package runtimeconfig

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

const nodeNameSeparators = ",|，、،"

type nodeNameTerm struct {
	text  string
	exact bool
}

func normalizeFilterName(value string) string {
	return norm.NFC.String(normalizedGroupName(value))
}

// ParseNodeNameFilter accepts alternatives and quoted full names. Two quotes
// inside a quoted name stand for a literal quote.
func ParseNodeNameFilter(raw string) ([]nodeNameTerm, error) {
	if !utf8.ValidString(raw) || utf8.RuneCountInString(raw) > 512 {
		return nil, errors.New("Node name filter must contain at most 512 characters.")
	}
	if strings.IndexFunc(raw, unicode.IsControl) >= 0 {
		return nil, errors.New("Node name filter cannot contain control characters.")
	}
	var terms []nodeNameTerm
	for raw = strings.TrimSpace(raw); raw != ""; raw = strings.TrimSpace(raw) {
		first, width := utf8.DecodeRuneInString(raw)
		switch {
		case strings.ContainsRune(nodeNameSeparators, first):
			raw = raw[width:]
		case first != '"':
			end := strings.IndexAny(raw, nodeNameSeparators)
			if end < 0 {
				end = len(raw)
			}
			if text := normalizeFilterName(raw[:end]); text != "" {
				terms = append(terms, nodeNameTerm{text: text})
			}
			raw = raw[end:]
		default:
			var value strings.Builder
			closed := false
			for i := 1; i < len(raw); i++ {
				if raw[i] != '"' {
					value.WriteByte(raw[i])
					continue
				}
				if i+1 < len(raw) && raw[i+1] == '"' {
					value.WriteByte('"')
					i++
					continue
				}
				raw = strings.TrimSpace(raw[i+1:])
				closed = true
				break
			}
			if !closed {
				return nil, errors.New("Close the double quotes around the full node name.")
			}
			text := normalizeFilterName(value.String())
			if text == "" {
				return nil, errors.New("Quoted node name cannot be empty.")
			}
			first, _ = utf8.DecodeRuneInString(raw)
			if raw != "" && !strings.ContainsRune(nodeNameSeparators, first) {
				return nil, errors.New("Separate node names with a comma or | after a closing quote.")
			}
			terms = append(terms, nodeNameTerm{text: text, exact: true})
		}
	}
	return terms, nil
}

func matchesNodeNameFilter(label string, terms []nodeNameTerm, empty bool) bool {
	if len(terms) == 0 {
		return empty
	}
	for _, term := range terms {
		if term.exact && label == term.text || !term.exact && strings.Contains(label, term.text) {
			return true
		}
	}
	return false
}
