// Package envsubst puts environment variables into the text of a YAML file
// before it is parsed, so that a configuration can take its endpoint, its
// credentials and its sizes from the environment, which is where a container
// is usually given them.
package envsubst

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

// reference matches "$${" (a literal "${") or one reference: ${NAME} or
// ${NAME:-default}.
var reference = regexp.MustCompile(`\$\$\{|\$\{([A-Za-z_][A-Za-z0-9_]*)(:-([^}]*))?\}`)

// simple matches text that means the same wherever it is put in a YAML
// document: unquoted, inside quotes, inside a longer string or in a flow
// collection. It cannot start a comment, end a string or look like a key.
var simple = regexp.MustCompile(`^-?[A-Za-z0-9_./~+][A-Za-z0-9_./~+:@%=-]*$`)

// Expand returns src with its references to environment variables replaced.
// lookup returns the value of a variable and whether it is set, as
// os.LookupEnv does.
//
//	${NAME}           the value of NAME; it is an error if NAME is not set
//	${NAME:-default}  the value of NAME, or default if NAME is not set or is empty
//	$${               a literal "${": nothing is replaced
//
// A line that is only a comment is left as it is.
//
// A value is put in as text and then read as YAML reads it there, so 5 is a
// number and true a boolean, just as if they had been typed. Text that must
// stay text whatever it holds, such as a password, goes in a reference that
// is alone inside quotes:
//
//	password: "${CLICKHOUSE_PASSWORD}"
//
// There any value is safe: Expand escapes what the quotes need escaped.
// Anywhere else (without quotes, or as part of a longer string) a value may
// hold only letters, digits and _ . / ~ + - : @ % =, and other text is
// reported as an error rather than put where it could change what the file
// means. Errors name the variable and the line, never the value.
func Expand(src []byte, lookup func(string) (string, bool)) ([]byte, error) {
	if !strings.Contains(string(src), "${") {
		return src, nil
	}
	var (
		out     strings.Builder
		missing = map[string]int{} // variable -> first line that needs it
	)
	lines := strings.SplitAfter(string(src), "\n")
	for i, line := range lines {
		if !strings.Contains(line, "${") || strings.HasPrefix(strings.TrimLeft(line, " \t"), "#") {
			out.WriteString(line)
			continue
		}
		if strings.Contains(reference.ReplaceAllString(line, " "), "${") {
			return nil, fmt.Errorf("line %d: a \"${\" that is not a reference: write ${NAME} or ${NAME:-default}, or $${ for the two characters themselves", i+1)
		}
		expanded, err := expandLine(line, lookup, func(name string) {
			if _, seen := missing[name]; !seen {
				missing[name] = i + 1
			}
		})
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", i+1, err)
		}
		out.WriteString(expanded)
	}
	if len(missing) > 0 {
		names := make([]string, 0, len(missing))
		for name := range missing {
			names = append(names, name)
		}
		sort.Slice(names, func(a, b int) bool {
			if missing[names[a]] != missing[names[b]] {
				return missing[names[a]] < missing[names[b]]
			}
			return names[a] < names[b]
		})
		for i, name := range names {
			names[i] = fmt.Sprintf("%s (line %d)", name, missing[name])
		}
		noun := "environment variable is"
		if len(names) > 1 {
			noun = "environment variables are"
		}
		return nil, fmt.Errorf("%s not set: %s", noun, strings.Join(names, ", "))
	}
	return []byte(out.String()), nil
}

func expandLine(line string, lookup func(string) (string, bool), missing func(string)) (string, error) {
	var out strings.Builder
	last := 0
	for _, m := range reference.FindAllStringSubmatchIndex(line, -1) {
		out.WriteString(line[last:m[0]])
		last = m[1]
		if m[2] < 0 { // "$${"
			out.WriteString("${")
			continue
		}
		name := line[m[2]:m[3]]
		value, set := lookup(name)
		if m[4] >= 0 { // has a default
			if !set || value == "" {
				value = line[m[6]:m[7]]
			}
		} else if !set {
			missing(name)
			continue
		}
		if !utf8.ValidString(value) {
			return "", fmt.Errorf("the value of %s is not valid UTF-8", name)
		}
		switch quote := quotedAlone(line[:m[0]], line[m[1]:]); {
		case value == "" || simple.MatchString(value) && !strings.HasSuffix(value, ":"):
			out.WriteString(value)
		case quote == '"':
			out.WriteString(escapeDouble(value))
		case quote == '\'':
			if strings.ContainsAny(value, "\n\r") {
				return "", fmt.Errorf("the value of %s has a line break, which single quotes cannot hold: use double quotes, \"${%s}\"", name, name)
			}
			out.WriteString(strings.ReplaceAll(value, "'", "''"))
		default:
			return "", fmt.Errorf("the value of %s has characters that are only safe in quotes: make the reference a quoted value of its own, \"${%s}\"", name, name)
		}
	}
	out.WriteString(line[last:])
	return out.String(), nil
}

// quotedAlone reports whether a reference is the whole of a quoted value: the
// text before it ends with a quote that opens a value, and the text after it
// starts with the same quote. It returns that quote, or 0.
func quotedAlone(before, after string) byte {
	if before == "" || after == "" {
		return 0
	}
	quote := before[len(before)-1]
	if quote != '"' && quote != '\'' || after[0] != quote {
		return 0
	}
	// The quote opens a value if nothing but a key, a dash or the start of a
	// flow collection comes before it.
	if lead := strings.TrimRight(before[:len(before)-1], " \t"); lead != "" && !strings.ContainsRune(":-[{,", rune(lead[len(lead)-1])) {
		return 0
	}
	// And it is closed right after the reference, with nothing but the end of
	// the value following.
	if rest := strings.TrimLeft(after[1:], " \t\r\n"); rest != "" && !strings.ContainsRune("#,]}", rune(rest[0])) {
		return 0
	}
	return quote
}

// escapeDouble writes text as the inside of a YAML double-quoted string.
func escapeDouble(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case r == '"':
			b.WriteString(`\"`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		case r == 0x85 || r == 0x2028 || r == 0x2029: // line breaks to YAML
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
