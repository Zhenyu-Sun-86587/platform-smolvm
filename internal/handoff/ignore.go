package handoff

import (
	"errors"
	"fmt"
	"strings"
)

var DefaultExcludes = []string{
	".DS_Store",
	"node_modules",
	".venv",
	"venv",
	"__pycache__",
	"target",
	".next",
	".nuxt",
	".cache",
	".pytest_cache",
	".mypy_cache",
	".ruff_cache",
}

type ignoreRule struct {
	negated  bool
	dirOnly  bool
	anchored bool
	hasSlash bool
	pattern  string
	base     string
}

func parseIgnoreLines(base, text string) []ignoreRule {
	var rules []ignoreRule
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSuffix(raw, "\r")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		negated := false
		if strings.HasPrefix(line, "!") {
			negated = true
			line = line[1:]
		}
		dirOnly := false
		if strings.HasSuffix(line, "/") {
			dirOnly = true
			line = line[:len(line)-1]
		}
		anchored := false
		if strings.HasPrefix(line, "/") {
			anchored = true
			line = line[1:]
		}
		if line == "" {
			continue
		}
		rules = append(rules, ignoreRule{
			negated:  negated,
			dirOnly:  dirOnly,
			anchored: anchored,
			hasSlash: strings.Contains(line, "/"),
			pattern:  line,
			base:     base,
		})
	}
	return rules
}

func globMatch(pattern, text string) bool {
	return globMatchRunes([]rune(pattern), []rune(text))
}

func globMatchRunes(p, t []rune) bool {
	pi, ti := 0, 0
	starPI, starTI := -1, 0
	starDouble := false

	for ti < len(t) {
		if pi+1 < len(p) && p[pi] == '*' && p[pi+1] == '*' {
			for pi < len(p) && p[pi] == '*' {
				pi++
			}
			if pi < len(p) && p[pi] == '/' {
				if globMatchRunes(p[pi+1:], t[ti:]) {
					return true
				}
			}
			starPI = pi
			starTI = ti
			starDouble = true
			continue
		}
		if pi < len(p) && p[pi] == '*' {
			starPI = pi + 1
			starTI = ti
			starDouble = false
			pi++
			continue
		}
		if pi < len(p) && ((p[pi] == '?' && t[ti] != '/') || p[pi] == t[ti]) {
			pi++
			ti++
			continue
		}
		if starPI >= 0 {
			if !starDouble && t[starTI] == '/' {
				return false
			}
			starTI++
			ti = starTI
			pi = starPI
			continue
		}
		return false
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}

func ruleMatches(rule ignoreRule, rel string, isDir bool) bool {
	if rule.dirOnly && !isDir {
		return false
	}
	scoped := rel
	if rule.base != "" {
		prefix := rule.base + "/"
		if !strings.HasPrefix(rel, prefix) {
			return false
		}
		scoped = rel[len(prefix):]
	}
	if rule.anchored || rule.hasSlash {
		return globMatch(rule.pattern, scoped)
	}
	name := scoped
	if idx := strings.LastIndexByte(scoped, '/'); idx >= 0 {
		name = scoped[idx+1:]
	}
	return globMatch(rule.pattern, name)
}

func isIgnored(rules, hardExcludes []ignoreRule, rel string, isDir bool) bool {
	ignored := false
	for _, r := range rules {
		if ruleMatches(r, rel, isDir) {
			ignored = !r.negated
		}
	}
	for _, r := range hardExcludes {
		if ruleMatches(r, rel, isDir) {
			ignored = !r.negated
		}
	}
	return ignored
}

// IsGitMetadataPath reports whether rel targets .git or anything inside .git/.
func IsGitMetadataPath(rel string) bool {
	return rel == ".git" || strings.HasPrefix(rel, ".git/")
}

// ValidateSymlinkChains ensures no chained symlink targets escape the workspace root or loop (>40 hops).
func ValidateSymlinkChains(links map[string]string) error {
	for name, target := range links {
		if err := ValidateSymlinkTarget(name, target); err != nil {
			return err
		}
		components := strings.Split(name, "/")
		components = components[:len(components)-1]
		pending := strings.Split(target, "/")
		hops := 0
		for len(pending) > 0 {
			next := pending[0]
			pending = pending[1:]
			switch next {
			case "", ".":
			case "..":
				if len(components) == 0 {
					return fmt.Errorf("symlink chain %q escapes workspace root", name)
				}
				components = components[:len(components)-1]
			default:
				components = append(components, next)
				joined := strings.Join(components, "/")
				if nested, ok := links[joined]; ok {
					hops++
					if hops > 40 {
						return fmt.Errorf("symlink chain %q exceeds 40 hops", name)
					}
					components = components[:len(components)-1]
					pending = append(strings.Split(nested, "/"), pending...)
				}
			}
		}
	}
	return nil
}

// ValidateRelPath verifies that rel is a safe workspace-relative POSIX path.
func ValidateRelPath(rel string) error {
	if rel == "" || len(rel) > 4096 || strings.HasPrefix(rel, "/") || strings.ContainsAny(rel, "\x00\\") {
		return fmt.Errorf("invalid relative handoff path %q", rel)
	}
	parts := strings.Split(rel, "/")
	if len(parts) > MaxDepth {
		return fmt.Errorf("handoff path %q exceeds depth limit", rel)
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || strings.HasPrefix(part, ".pock-stage-") {
			return fmt.Errorf("invalid relative handoff path %q", rel)
		}
	}
	return nil
}

// ValidateSymlinkTarget ensures a symlink target is relative and never escapes the workspace root.
func ValidateSymlinkTarget(rel, target string) error {
	if target == "" || strings.HasPrefix(target, "/") || strings.ContainsAny(target, "\x00\\") {
		return fmt.Errorf("symlink %q target %q must be relative", rel, target)
	}
	components := strings.Split(rel, "/")
	components = components[:len(components)-1]
	for _, part := range strings.Split(target, "/") {
		switch part {
		case "", ".":
		case "..":
			if len(components) == 0 {
				return errors.New("symlink escapes workspace root")
			}
			components = components[:len(components)-1]
		default:
			components = append(components, part)
		}
	}
	return nil
}

func isValidHexSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < 64; i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}
