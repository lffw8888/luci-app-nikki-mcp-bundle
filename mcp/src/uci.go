package main

import (
	"os"
	"strings"
)

// Minimal UCI file parser (read-only). Enough for /etc/config/nikki.

type uciSection struct {
	Type string
	Name string // may be empty for anonymous sections
	// TypeIndex is the section's index among sections of the same
	// type, matching UCI's @type[index] addressing for anonymous
	// sections.
	TypeIndex int
	Options   map[string][]string
}

func (s *uciSection) get(key string) string {
	if v, ok := s.Options[key]; ok && len(v) > 0 {
		return v[0]
	}
	return ""
}

func parseUCIFile(path string) ([]*uciSection, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseUCI(string(data)), nil
}

func parseUCI(text string) []*uciSection {
	var sections []*uciSection
	var cur *uciSection
	typeCounts := map[string]int{}
	for _, line := range strings.Split(text, "\n") {
		fields := uciFields(strings.TrimSpace(line))
		if len(fields) == 0 {
			continue
		}
		switch fields[0] {
		case "config":
			cur = &uciSection{Options: map[string][]string{}}
			if len(fields) > 1 {
				cur.Type = fields[1]
			}
			if len(fields) > 2 {
				cur.Name = fields[2]
			}
			cur.TypeIndex = typeCounts[cur.Type]
			typeCounts[cur.Type]++
			sections = append(sections, cur)
		case "option", "list":
			if cur != nil && len(fields) >= 3 {
				cur.Options[fields[1]] = append(cur.Options[fields[1]], fields[2])
			}
		}
	}
	return sections
}

// uciFields splits a UCI line honoring single/double quotes and # comments.
func uciFields(line string) []string {
	var fields []string
	var cur strings.Builder
	var quote byte
	inField := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			} else if c == '\\' && quote == '"' && i+1 < len(line) {
				i++
				cur.WriteByte(line[i])
			} else {
				cur.WriteByte(c)
			}
			continue
		}
		switch {
		case c == '\'' || c == '"':
			quote = c
			inField = true
		case c == '#':
			if inField {
				fields = append(fields, cur.String())
			}
			return fields
		case c == ' ' || c == '\t':
			if inField {
				fields = append(fields, cur.String())
				cur.Reset()
				inField = false
			}
		default:
			cur.WriteByte(c)
			inField = true
		}
	}
	if inField {
		fields = append(fields, cur.String())
	}
	return fields
}

func findSection(sections []*uciSection, typ, name string) *uciSection {
	for _, s := range sections {
		if s.Type == typ && (name == "" || s.Name == name) {
			return s
		}
	}
	return nil
}
