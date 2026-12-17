package plan

import (
	"strings"
	"unicode"
)

// obfuscate writes a SQL statement the way the collector's database
// receivers report it. They do not report the text a client sent: they run
// it through the Datadog agent's obfuscator (pkg/obfuscate), which replaces
// literals and numbered parameters ($1) with ?, puts one space between
// tokens, and reduces a list of replaced values to one, so that
//
//	INSERT INTO t (a, b) VALUES ($1, $2)
//
// is reported as
//
//	INSERT INTO t ( a, b ) VALUES ( ? )
//
// This follows that code's filters for the shapes statements in a topology
// take, quirks included (a comma between two replaced values goes, so
// "SET a = $1, b = $2" becomes "SET a = ? b = ?"). NULL and booleans are
// kept, as the receivers configure it; bind variables (:1) and named
// parameters (@p0) are not literals and stay. It is for SQL: other text is
// split into tokens the same way, and comes back as it is only when a quote
// in it is not closed.
func obfuscate(sql string) string {
	toks := sqlTokens(sql)
	if toks == nil {
		return sql
	}
	var out strings.Builder
	// filter counts the replaced values of the group it is in, multi the
	// groups: "( ?, ? ), ( ?, ? )" is one "( ? )".
	filter, multi := 0, 0
	last := sqlNone
	for _, t := range toks {
		kind, text, keep := t.kind, t.text, true
		switch {
		case kind == sqlEnd:
			kind, keep = sqlGroupable, false
		case kind == sqlValue, kind == sqlMark, kind == sqlQuoted && last == sqlEquals:
			kind, text = sqlGroupable, "?"
		}
		if (last == sqlOpen && kind == sqlGroupable) || (kind == sqlOpen && multi > 0) {
			multi++
		}
		switch {
		case multi > 0 && last == sqlGroupableOpen && (kind == sqlID || kind == sqlStart):
			// A group that turns out to be a nested query is not folded.
			filter, multi = 0, 0
			text = "( " + text
		case kind == sqlGroupable:
			if filter++; filter > 1 {
				keep = false
			}
		case filter > 0 && kind == sqlComma:
			kind, keep = sqlGroupable, false
		case multi > 1:
			if kind == sqlOpen {
				kind = sqlGroupableOpen
			} else {
				kind = sqlGroupable
			}
			keep = false
		case kind != sqlComma && kind != sqlOpen && kind != sqlClose:
			filter, multi = 0, 0
		}
		if keep {
			if out.Len() > 0 && kind != sqlComma && !(kind == sqlEquals && last == sqlColon) {
				out.WriteByte(' ')
			}
			out.WriteString(text)
		}
		last = kind
	}
	if out.Len() == 0 {
		return sql
	}
	return out.String()
}

const (
	sqlNone          = iota
	sqlOther         // keywords, operators, bind variables: written as they are
	sqlID            // a name
	sqlStart         // SELECT, UPDATE, DELETE: what a nested query starts with
	sqlOpen          // (
	sqlClose         // )
	sqlComma         // ,
	sqlEquals        // =
	sqlColon         // :
	sqlEnd           // ;
	sqlMark          // ? as the statement has it
	sqlValue         // a literal or a numbered parameter
	sqlQuoted        // "a name", or a string after =
	sqlGroupable     // replaced or dropped: part of a group of values
	sqlGroupableOpen // a ( dropped with its group
)

type sqlTok struct {
	kind int
	text string
}

// sqlKeywords are the words the obfuscator knows apart from names.
var sqlKeywords = map[string]int{
	"SELECT": sqlStart, "UPDATE": sqlStart, "DELETE": sqlStart,
	"NULL": sqlOther, "TRUE": sqlOther, "FALSE": sqlOther, "SAVEPOINT": sqlOther, "LIMIT": sqlOther,
	"AS": sqlOther, "ALTER": sqlOther, "CREATE": sqlOther, "GRANT": sqlOther, "REVOKE": sqlOther,
	"COMMIT": sqlOther, "BEGIN": sqlOther, "TRUNCATE": sqlOther, "DROP": sqlOther, "FROM": sqlOther,
	"INSERT": sqlOther, "INTO": sqlOther, "JOIN": sqlOther,
}

// sqlTokens splits a statement into tokens; nil when a quote is not closed.
func sqlTokens(sql string) []sqlTok {
	r := []rune(sql)
	var out []sqlTok
	word := func(ch rune) bool { return unicode.IsLetter(ch) || ch == '_' || ch == '@' }
	digit := func(ch rune) bool { return ch >= '0' && ch <= '9' }
	at := func(i int) rune {
		if i < len(r) {
			return r[i]
		}
		return 0
	}
	// quoted returns the index after the closing quote of a string that
	// opens at i, where a doubled quote is the quote itself; -1 if none.
	quoted := func(i int) int {
		q := r[i]
		for j := i + 1; j < len(r); j++ {
			if r[j] != q {
				continue
			}
			if at(j+1) == q {
				j++
				continue
			}
			return j + 1
		}
		return -1
	}
	number := func(i int) int {
		j := i
		for digit(at(j)) || at(j) == '.' || at(j) == '_' && digit(at(j+1)) {
			j++
		}
		if (at(j) == 'e' || at(j) == 'E') && (digit(at(j+1)) || (at(j+1) == '+' || at(j+1) == '-') && digit(at(j+2))) {
			for j += 2; digit(at(j)); j++ {
			}
		}
		return j
	}
	for i := 0; i < len(r); {
		ch := r[i]
		switch {
		case unicode.IsSpace(ch):
			i++
		case word(ch):
			j := i + 1
			for word(at(j)) || digit(at(j)) || at(j) == '#' || at(j) == '.' || at(j) == '*' || at(j) == '$' {
				j++
			}
			text := string(r[i:j])
			kind, ok := sqlKeywords[strings.ToUpper(text)]
			if !ok {
				kind = sqlID
			}
			out = append(out, sqlTok{kind, text})
			i = j
		case digit(ch):
			j := number(i)
			out = append(out, sqlTok{sqlValue, string(r[i:j])})
			i = j
		case ch == '\'' || ch == '"' || ch == '`':
			j := quoted(i)
			if j < 0 {
				return nil
			}
			switch ch {
			case '\'':
				out = append(out, sqlTok{sqlValue, string(r[i:j])})
			case '"':
				out = append(out, sqlTok{sqlQuoted, string(r[i:j])})
			default:
				out = append(out, sqlTok{sqlID, string(r[i+1 : j-1])})
			}
			i = j
		case ch == '$' && (digit(at(i+1)) || at(i+1) == '?'):
			j := i + 2
			for digit(at(j)) {
				j++
			}
			out = append(out, sqlTok{sqlValue, string(r[i:j])})
			i = j
		case ch == '-' && at(i+1) == '-':
			for i < len(r) && r[i] != '\n' {
				i++
			}
		case ch == '/' && at(i+1) == '*':
			j := strings.Index(string(r[i+2:]), "*/")
			if j < 0 {
				return nil
			}
			i += 2 + len([]rune(string(r[i+2:])[:j])) + 2
		case ch == '-' && digit(at(i+1)):
			j := number(i + 1)
			out = append(out, sqlTok{sqlValue, string(r[i:j])})
			i = j
		case ch == ':':
			switch next := at(i + 1); {
			case next == ':':
				out = append(out, sqlTok{sqlOther, "::"})
				i += 2
			case word(next) || digit(next):
				j := i + 1
				for word(at(j)) || digit(at(j)) || at(j) == '.' {
					j++
				}
				out = append(out, sqlTok{sqlOther, string(r[i:j])})
				i = j
			default:
				out = append(out, sqlTok{sqlColon, ":"})
				i++
			}
		default:
			kind := sqlOther
			switch ch {
			case '(':
				kind = sqlOpen
			case ')':
				kind = sqlClose
			case ',':
				kind = sqlComma
			case '=':
				kind = sqlEquals
			case ';':
				kind = sqlEnd
			case '?':
				kind = sqlMark
			}
			n := 1
			if kind == sqlOther {
				switch two := string(ch) + string(at(i+1)); two {
				case "<>", "<=", ">=", "!=", "||":
					n = 2
				}
			}
			out = append(out, sqlTok{kind, string(r[i : i+n])})
			i += n
		}
	}
	return out
}
