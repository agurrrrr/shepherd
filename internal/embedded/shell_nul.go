package embedded

import "strings"

// Git Bash has no nul device. It opens the cmd.exe name like any other file
// name, so `cmd 2>nul` leaves a real file called nul in the working directory,
// and Git for Windows then fails every `git add -A` of that folder. Models
// write it because they know the host is Windows. Windows resolves devices by
// the part before the first dot, so `2>nul.log` makes a real file named
// nul.log that Git cannot open either.
//
// This file has no build tag: the rewrite is plain string work, so it is
// tested on every platform.

// rewriteNulRedirects points redirections to or from nul (or nul.*) at
// /dev/null: `cmd 2>nul` becomes `cmd 2>/dev/null`.
//
// Only shell code changes. Quoted text, comments and here-document bodies keep
// the name, because `cmd /c "dir >nul"` and a batch file written with
// `cat <<EOF` are right to use it. The scan follows quotes and parentheses, not
// the whole grammar: a `case` pattern without its opening parenthesis ends an
// enclosing "$(...)" early.
func rewriteNulRedirects(command string) string {
	if !strings.Contains(strings.ToLower(command), "nul") {
		return command
	}

	var out strings.Builder
	copied := 0            // command[:copied] is already in out
	var open []byte        // closers of the open quotes and substitutions
	var hereDocs []hereDoc // opened on this line, bodies start on the next
	inside := func(closer byte) bool {
		return len(open) > 0 && open[len(open)-1] == closer
	}
	toggle := func(closer byte) {
		if inside(closer) {
			open = open[:len(open)-1]
		} else {
			open = append(open, closer)
		}
	}

	for i := 0; i < len(command); {
		c := command[i]
		switch {
		case c == '\\':
			i += 2
		case c == '`':
			toggle('`')
			i++
		case c == '"':
			toggle('"')
			i++
		case c == '$' && strings.HasPrefix(command[i:], "$("):
			open = append(open, ')')
			i += 2
		case inside('"'):
			i++
		case c == '\'':
			i = skipSingleQuoted(command, i)
		case c == '(':
			open = append(open, ')')
			i++
		case c == ')' && inside(')'):
			open = open[:len(open)-1]
			i++
		case c == '#' && startsWord(command, i):
			for i < len(command) && command[i] != '\n' {
				i++
			}
		case c == '\n':
			i++
			for _, doc := range hereDocs {
				i = doc.skipBody(command, i)
			}
			hereDocs = nil
		case c == '<' || c == '>':
			op := redirectOperator(command[i:])
			i += len(op)
			for i < len(command) && (command[i] == ' ' || command[i] == '\t') {
				i++
			}
			switch op {
			case "<<<":
			case "<<", "<<-":
				hereDocs = append(hereDocs, hereDoc{
					delimiter: hereDocDelimiter(command[i:]),
					stripTabs: op == "<<-",
				})
			default:
				if n := nulWord(command[i:]); n > 0 {
					out.WriteString(command[copied:i])
					out.WriteString("/dev/null")
					i += n
					copied = i
				}
			}
		default:
			i++
		}
	}
	out.WriteString(command[copied:])
	return out.String()
}

// redirectOperator returns the redirection operator s starts with.
func redirectOperator(s string) string {
	for _, op := range []string{"<<<", "<<-", "<<", "<>", "<&", ">>", ">|", ">&"} {
		if strings.HasPrefix(s, op) {
			return op
		}
	}
	return s[:1]
}

// nulWord returns the length of the shell word s starts with when that word is
// nul or nul.*, in any case and with or without quotes. Otherwise it returns 0.
func nulWord(s string) int {
	word := s
	if i := strings.IndexAny(s, " \t\n;|&<>()`"); i >= 0 {
		word = s[:i]
	}
	name := word
	if len(name) >= 2 && (name[0] == '"' || name[0] == '\'') && name[len(name)-1] == name[0] {
		name = name[1 : len(name)-1]
	}
	if !isNulName(name) {
		return 0
	}
	return len(word)
}

// isNulName reports whether name is the Windows null device or an extension
// of it such as nul.log. Keep this in step with checkpoint.IsNulName.
func isNulName(name string) bool {
	name = strings.ToLower(name)
	if i := strings.IndexByte(name, '.'); i >= 0 {
		name = name[:i]
	}
	return strings.TrimRight(name, " ") == "nul"
}

// startsWord reports whether a shell word can start at s[i], which is what
// makes a # there a comment.
func startsWord(s string, i int) bool {
	return i == 0 || strings.IndexByte(" \t\n;|&<>()`", s[i-1]) >= 0
}

// skipSingleQuoted returns the index after the '...' or $'...' string whose
// opening quote is s[i]. Only $'...' has backslash escapes.
func skipSingleQuoted(s string, i int) int {
	escapes := i > 0 && s[i-1] == '$'
	for i++; i < len(s); i++ {
		switch {
		case s[i] == '\'':
			return i + 1
		case s[i] == '\\' && escapes:
			i++
		}
	}
	return len(s)
}

// hereDoc is a here-document whose body has not started yet.
type hereDoc struct {
	delimiter string
	stripTabs bool // <<- ignores leading tabs
}

// hereDocDelimiter returns the delimiter word s starts with, without quotes.
func hereDocDelimiter(s string) string {
	if s != "" && (s[0] == '\'' || s[0] == '"') {
		if n := strings.IndexByte(s[1:], s[0]); n >= 0 {
			return s[1 : 1+n]
		}
	}
	if i := strings.IndexAny(s, " \t\n;|&<>()"); i >= 0 {
		s = s[:i]
	}
	return strings.TrimPrefix(s, `\`)
}

// skipBody returns the index after the delimiter line of the body that starts
// at s[i]. Without such a line it returns i: the << was not a here-document
// (a shift in $((1 << n)), for example).
func (d hereDoc) skipBody(s string, i int) int {
	for at := i; at < len(s); {
		line, _, _ := strings.Cut(s[at:], "\n")
		at += len(line) + 1
		if d.stripTabs {
			line = strings.TrimLeft(line, "\t")
		}
		if line == d.delimiter {
			return min(at, len(s))
		}
	}
	return i
}
