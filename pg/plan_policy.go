package pg

import "strings"

// With parameters (or explicit Prepare), Parse itself enforces the
// single-statement rule and infers all parameter types.
func (s *statementCache) planName(query string) string {
	if s.capacity <= 0 || len(query) > maxQueryBytes || s.conservative && !stableSQL(query) {
		return ""
	}
	return s.name(query)
}

const sqlSpace = " \t\n\r\f\v"

// An argument-free call may be a script. Leave commands and possible
// scripts to Simple, including ambiguous semicolons in quoted strings.
// Inspecting the statement list must not add the inspection to that list.
func (s *statementCache) cacheQuery(query string) bool {
	if s.capacity <= 0 || s.conservative || len(query) > maxQueryBytes {
		return false
	}
	if s.entries[query] != nil {
		// A previous Parse has already checked the statement boundary.
		return true
	}
	q := strings.TrimSuffix(strings.Trim(query, sqlSpace), ";")
	if strings.Contains(q, ";") {
		return false
	}
	for {
		q = strings.TrimLeft(q, sqlSpace+"(")
		switch {
		case strings.HasPrefix(q, "--"):
			i := strings.IndexAny(q, "\r\n")
			if i < 0 {
				return false
			}
			q = q[i+1:]
		case strings.HasPrefix(q, "/*"):
			_, tail, ok := strings.Cut(q, "*/")
			if !ok {
				return false
			}
			q = tail
		default:
			word, _ := sqlWord(q)
			switch word {
			case "select", "with", "values", "table", "insert", "update", "delete", "merge":
				return !strings.Contains(strings.ToLower(query), "pg_prepared_statements")
			}
			return false
		}
	}
}

// CommandComplete only says SET or RESET. Preserve names for a small list
// of execution settings, including the planner choice made on each Bind.
// For a script the tag cannot be attributed to a single setting.
func keepPlansOnSet(query string) bool {
	q := strings.TrimSuffix(strings.Trim(query, sqlSpace), ";")
	if strings.Contains(q, ";") {
		return false
	}
	first, q := sqlWord(q)
	if first != "set" && first != "reset" {
		return false
	}
	word, q := sqlWord(strings.TrimLeft(q, sqlSpace))
	if word == "local" || word == "session" {
		word, _ = sqlWord(strings.TrimLeft(q, sqlSpace))
	}
	return executionSetting(word)
}

func executionSetting(name string) bool {
	switch name {
	case "plan_cache_mode", "statement_timeout", "lock_timeout", "transaction_timeout",
		"idle_in_transaction_session_timeout", "idle_session_timeout", "application_name":
		return true
	}
	return false
}

// A direct call to set_config reports only its enclosing command tag.
// Only exempt a complete literal first argument. A parameter, expression
// or ambiguous match costs a fresh Parse.
func setsConfig(query string) bool {
	if !strings.Contains(query, "_") {
		return false
	}
	q := strings.ToLower(query)
	for {
		_, rest, found := strings.Cut(q, "set_config")
		if !found {
			return false
		}
		q = rest
		args, ok := strings.CutPrefix(strings.TrimLeft(rest, sqlSpace), "(")
		if !ok {
			return true
		}
		key, _, ok := strings.Cut(args, ",")
		key = strings.Trim(key, sqlSpace)
		if !ok || len(key) < 2 || key[0] != '\'' || key[len(key)-1] != '\'' || !executionSetting(key[1:len(key)-1]) {
			return true
		}
	}
}

// PostgreSQL revalidates a name using its original parameter OIDs. An
// assignment cast can succeed with a different meaning. An unchanged
// search_path can also acquire an earlier object. The conservative
// policy requires explicit stable casts and qualified object names.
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
