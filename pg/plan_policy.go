package pg

import "strings"

// PostgreSQL revalidates a named statement using the original parameter
// OIDs. Assignment casts can then succeed with a different meaning. Even
// an unchanged search_path can acquire a new, earlier object. There is no
// notification that lets a client detect either change on every backend.
//
// Only keep names for a conservative subset of SQL. Each parameter has an
// explicit, stable type, and object references are qualified. Anything
// outside the subset still runs in one unnamed batch for scalar inputs.
// This check never rewrites SQL or supplies parameter types to Parse.
func (s *statementCache) planName(query string) string {
	if s.capacity <= 0 || len(query) > 64<<10 || !stableSQL(query) {
		return ""
	}
	return s.name(query)
}

const sqlSpace = " \t\n\r\f\v"

func stableSQL(query string) bool {
	if strings.Contains(query, "--") || strings.Contains(query, "/*") {
		return false
	}
	query = strings.TrimSuffix(strings.TrimSpace(query), ";")
	first, q := sqlWord(query)
	switch first {
	case "select", "insert", "values", "delete":
	case "update":
		var ok bool
		q, ok = relation(q)
		if !ok {
			return false
		}
	default:
		return false
	}
	for {
		q = strings.TrimLeft(q, sqlSpace)
		if q == "" {
			return true
		}
		switch q[0] {
		case '$':
			var ok bool
			q, ok = castParameter(q[1:])
			if !ok {
				return false
			}
		case '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
			q = strings.TrimLeft(q, "0123456789")
		case ',', '(', ')', '[', ']', '+', '-', '*', '/', '=', '<', '>', '%':
			q = q[1:]
		default:
			word, rest := sqlWord(q)
			if word == "" {
				return false
			}
			if strings.HasPrefix(rest, ".") {
				// Only a column reference is safe here. A new function
				// overload can supersede even a qualified function call.
				name, tail := sqlWord(rest[1:])
				if name == "" || strings.HasPrefix(strings.TrimLeft(tail, sqlSpace), "(") {
					return false
				}
				q = tail
				continue
			}
			switch word {
			case "from", "into", "join":
				var ok bool
				rest, ok = relation(rest)
				if !ok {
					return false
				}
			case "where", "returning", "and", "or", "not", "true", "false", "null", "limit", "offset", "asc", "desc", "distinct", "all", "any", "in", "on", "having":
			case "is":
				if strings.HasPrefix(strings.TrimLeft(rest, sqlSpace), "(") {
					return false
				}
			case "values":
				if first != "insert" {
					return false
				}
			case "as", "set":
				if word == "set" && first != "update" {
					return false
				}
				name, tail := sqlWord(strings.TrimLeft(rest, sqlSpace))
				if name == "" {
					return false
				}
				rest = tail
			default:
				return false
			}
			q = rest
		}
	}
}

func relation(q string) (string, bool) {
	schema, rest := sqlWord(strings.TrimLeft(q, sqlSpace))
	if schema == "" || !strings.HasPrefix(rest, ".") {
		return "", false
	}
	name, tail := sqlWord(rest[1:])
	// FROM schema.name(...) can invoke a set-returning function.
	return tail, name != "" && !strings.HasPrefix(strings.TrimLeft(tail, sqlSpace), "(")
}

// Require the cast immediately after every positional parameter. SQL
// spellings such as integer resolve directly to catalog types. Ordinary
// names such as int4 and text can be shadowed, even by a temporary type.
func castParameter(q string) (string, bool) {
	digits := len(q)
	q = strings.TrimLeft(q, "0123456789")
	if digits == len(q) {
		return "", false
	}
	rest, ok := strings.CutPrefix(strings.TrimLeft(q, sqlSpace), "::")
	if !ok {
		return "", false
	}
	typ, rest := sqlWord(strings.TrimLeft(rest, sqlSpace))
	switch typ {
	case "int", "integer", "smallint", "bigint", "boolean", "real", "numeric", "decimal", "varchar", "timestamp", "time":
		return rest, true
	case "pg_catalog":
		if strings.HasPrefix(rest, ".") {
			name, tail := sqlWord(rest[1:])
			return tail, name != ""
		}
	}
	return "", false
}

func sqlWord(s string) (string, string) {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '_' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || i > 0 && '0' <= c && c <= '9' {
			continue
		}
		return strings.ToLower(s[:i]), s[i:]
	}
	return strings.ToLower(s), ""
}
