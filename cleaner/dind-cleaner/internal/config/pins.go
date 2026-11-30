package config

import "strings"

type Patterns []string

func (patterns Patterns) Match(names ...string) bool {
	for _, pattern := range patterns {
		for _, name := range names {
			if globMatch(pattern, name) {
				return true
			}
		}
	}
	return false
}

func globMatch(pattern, name string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == name
	}
	if !strings.HasPrefix(name, parts[0]) {
		return false
	}
	name = name[len(parts[0]):]
	last := parts[len(parts)-1]
	for _, part := range parts[1 : len(parts)-1] {
		i := strings.Index(name, part)
		if i < 0 {
			return false
		}
		name = name[i+len(part):]
	}
	return strings.HasSuffix(name, last)
}

// isBareRepository reports whether an image pattern names a repository with
// no tag, no digest and no wildcard. Docker lists an image as repository:tag
// or repository@digest, so such a pattern matches nothing.
func isBareRepository(pattern string) bool {
	name := pattern[strings.LastIndex(pattern, "/")+1:]
	return !strings.Contains(pattern, "*") && !strings.ContainsAny(name, ":@")
}

func parsePatterns(value string) Patterns {
	var patterns Patterns
	for _, field := range strings.Split(value, ",") {
		if field = strings.TrimSpace(field); field != "" {
			patterns = append(patterns, field)
		}
	}
	return patterns
}
