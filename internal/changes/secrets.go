package changes

import (
	"regexp"
	"strings"
)

type Finding struct {
	Path    string
	Line    int // line number within the diff text sent to the model
	Rule    string
	Preview string // masked
}

type rule struct {
	name string
	re   *regexp.Regexp
}

var rules = []rule{
	{"private key", regexp.MustCompile(`-----BEGIN (?:RSA |EC |DSA |OPENSSH |PGP |ENCRYPTED )?PRIVATE KEY`)},
	{"AWS access key", regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`)},
	{"GitHub token", regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{36,}|github_pat_[A-Za-z0-9_]{22,})\b`)},
	{"API key (sk-...)", regexp.MustCompile(`\bsk-(?:or-|ant-|proj-|live-)?[A-Za-z0-9_\-]{20,}`)},
	{"Stripe key", regexp.MustCompile(`\b[rs]k_live_[A-Za-z0-9]{16,}`)},
	{"Slack token", regexp.MustCompile(`\bxox[abprs]-[A-Za-z0-9-]{10,}`)},
	{"Google API key", regexp.MustCompile(`\bAIza[0-9A-Za-z\-_]{35}\b`)},
	{"JWT", regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`)},
	{"connection string with password", regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://[^\s:/@"']+:[^\s@/"']{4,}@[^\s"']+`)},
	{"hard-coded secret", regexp.MustCompile(`(?i)\b[\w.-]*(?:password|passwd|pwd|secret|api[_-]?key|access[_-]?token|auth[_-]?token|client[_-]?secret)[\w.-]*["']?\s*[:=]\s*["'][^"'\s]{8,}["']`)},
}

// placeholders that look like secrets but are not
var benign = regexp.MustCompile(`(?i)(example|placeholder|changeme|your[_-]?|xxxx|<.*>|\$\{|process\.env|os\.environ|getenv|dummy|test(?:ing)?[_-]?(?:key|secret|password))`)

// Scan checks the added lines of every file that will be sent to the model.
func Scan(files []File) []Finding {
	var out []Finding
	for _, f := range files {
		if f.Mode != SendDiff {
			continue
		}
		for i, line := range strings.Split(f.Diff, "\n") {
			if !strings.HasPrefix(line, "+") {
				continue
			}
			for _, r := range rules {
				m := r.re.FindString(line)
				if m == "" || benign.MatchString(m) {
					continue
				}
				out = append(out, Finding{Path: f.Path, Line: i, Rule: r.name, Preview: mask(strings.TrimSpace(line[1:]), m)})
				break
			}
		}
	}
	return out
}

func mask(line, secret string) string {
	keep := 4
	if len(secret) <= 8 {
		keep = 1
	}
	masked := secret[:keep] + strings.Repeat("*", 8)
	line = strings.Replace(line, secret, masked, 1)
	if len(line) > 100 {
		line = line[:100] + "…"
	}
	return line
}

// Redact replaces every secret match in the diffs with [REDACTED].
func Redact(files []File) {
	for i := range files {
		if files[i].Mode != SendDiff {
			continue
		}
		for _, r := range rules {
			files[i].Diff = r.re.ReplaceAllStringFunc(files[i].Diff, func(m string) string {
				if benign.MatchString(m) {
					return m
				}
				return "[REDACTED]"
			})
		}
	}
}

// Exclude marks every file that has a finding as Excluded.
func Exclude(files []File, findings []Finding) {
	bad := map[string]bool{}
	for _, f := range findings {
		bad[f.Path] = true
	}
	for i := range files {
		if bad[files[i].Path] {
			files[i].Mode = Excluded
			files[i].Reason = "possible secret detected"
		}
	}
}
