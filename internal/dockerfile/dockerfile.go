// Package dockerfile holds the small Dockerfile helpers shared by the build
// request validator and the Agent's provenance fallback. LogicalLines is
// deliberately not a full Dockerfile parser: both callers only need image
// references, and anything they cannot resolve is rejected or ignored.
package dockerfile

import (
	"path"
	"strings"
)

// SecretIDs returns the RUN --mount=type=secret ids in first-seen order,
// deduplicated. The id is resolved as BuildKit does: id, then source, then
// path.Base(target). A secret mount with no resolvable id is returned as "" so
// callers reject it rather than ignoring it.
func SecretIDs(text string) []string {
	var ids []string
	seen := map[string]bool{}
	for _, line := range LogicalLines(text) {
		fields := strings.Fields(line)
		if len(fields) == 0 || !strings.EqualFold(fields[0], "RUN") {
			continue
		}
		for _, field := range fields[1:] {
			if !strings.HasPrefix(field, "--") {
				break
			}
			if !strings.HasPrefix(field, "--mount=") {
				continue
			}
			mountType, id, source, target := "", "", "", ""
			for _, opt := range strings.Split(strings.TrimPrefix(field, "--mount="), ",") {
				key, value, ok := strings.Cut(opt, "=")
				if !ok {
					continue
				}
				switch strings.ToLower(key) {
				case "type":
					mountType = strings.ToLower(value)
				case "id":
					id = value
				case "source":
					source = value
				case "target":
					target = value
				}
			}
			if id == "" {
				id = source
			}
			if id == "" && target != "" {
				id = path.Base(target)
			}
			if mountType == "secret" && !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	return ids
}

// LogicalLines joins continuation lines and drops full-line comments.
func LogicalLines(text string) []string {
	var out []string
	var current strings.Builder
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSuffix(raw, "\r")
		if current.Len() == 0 {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue
			}
		}
		trimmed := strings.TrimRight(line, " \t")
		continuation := strings.HasSuffix(trimmed, "\\")
		if continuation {
			trimmed = strings.TrimRight(strings.TrimSuffix(trimmed, "\\"), " \t")
		}
		if current.Len() > 0 {
			current.WriteByte(' ')
		}
		current.WriteString(strings.TrimSpace(trimmed))
		if !continuation {
			out = append(out, current.String())
			current.Reset()
		}
	}
	if current.Len() > 0 {
		out = append(out, current.String())
	}
	return out
}
