package cli

// A shell command line split into simple commands and pipelines, for the
// harness gate (hook.go): what an agent is about to run reaches that gate as
// one line of shell text, and the gate has to know which of its simple
// commands call hauntty, what their output is piped or redirected into, and
// whether they sit in a loop or a command substitution. Text inside quotes or
// inside a here-document body is never a command, so the split follows the
// shell's own rules for quotes, escapes, substitutions, reserved words and
// loops rather than cutting the line at blanks and pipes.
//
// splitShell is pure: it reads the string it is given and never runs a shell.
// What it cannot split with certainty is an error, and the gate then does
// nothing: a refusal is always better than a split that puts a command where
// the shell sees text.

import (
	"fmt"
	"strings"
)

// maxShellNesting is how deep a line may nest command substitutions, process
// substitutions, groups and loops. A line deeper than that is not something
// an agent types, and a splitter that recursed through it would be told what
// to do by its input.
const maxShellNesting = 64

// shellWord is one word of a simple command.
type shellWord struct {
	Text string // the word after quote removal (see "Word text" below)
	Raw  string // the word exactly as written: the bytes src[start:end] of the word
}

// shellRedir is one redirection of a simple command (or of a compound command).
type shellRedir struct {
	Fd     int    // the descriptor number written right before the operator (2 in 2>&1); -1 when none was written
	Op     string // one of ">", ">>", ">|", "<", "<>", "<<", "<<-", "<<<", ">&", "<&", "&>", "&>>"
	Target string // the word after the operator, quotes removed; for << and <<- the delimiter word, quotes removed
}

// shellCmd is one command of the line.
type shellCmd struct {
	Words   []shellWord  // leading NAME=value assignments, then the command name and its arguments; redirections are not words
	Redirs  []shellRedir // its redirections, in the order written
	Pipe    int          // index into the []shellPipe returned: the pipeline it is a stage of
	Stage   int          // its position in that pipeline, from 0
	Loop    bool         // it is inside the do … done body of a for, while or until loop (at any depth)
	Subst   bool         // it is inside $(…), `…`, <(…) or >(…) (at any depth)
	Keyword string       // "" for a simple command; for a compound command that is a stage of a pipeline: "for", "while", "until", "if", "{" or "(" (Words is then empty)
	Start   int          // byte offset in src of the first byte of the command (its first word, keyword or redirection)
}

// shellPipe is one pipeline: one or more stages joined by | or |&.
type shellPipe struct {
	Start, End int // byte offsets in src: the first byte of its first stage, and one past the last byte of its last stage (that stage's redirections and their targets included; trailing blanks excluded)
}

// splitShell splits a shell command line into the simple commands and the
// pipelines a POSIX shell would run from it. The commands come back sorted by
// the offset they start at, the pipelines numbered by the offset of theirs, so
// that pipeline 0 is the one that starts first. Offsets are always into src,
// also for the commands of a $(…) substitution. What the split cannot be
// certain of is an error, and no half split comes back with it.
func splitShell(src string) ([]shellCmd, []shellPipe, error) {
	p := &shellParser{src: src, stop: len(src), heredoc: new(shellHeredocQueue)}
	if _, err := p.parseList(noStops); err != nil {
		return nil, nil, err
	}
	return p.sortedCmds(), p.numberedPipes(), nil
}

// shellParser is one walk of the source line. Every range it walks is a range
// of that same string, so an offset it hands back is an offset in the line the
// caller passed. A compound command or a substitution hands its inner text to
// a parser of its own, one level deeper, whose commands and pipelines the
// parent then takes over.
type shellParser struct {
	src     string
	stop    int // one past the last byte this parser may read
	pos     int // the next byte to read
	depth   int // how deep inside substitutions, groups and loops it stands
	loop    bool
	subst   bool
	cmds    []shellCmd
	pipes   []shellPipe  // in the order this parser found them, not yet numbered
	jobs    []shellSubst // substitutions of the word being read, waiting to be read
	heredoc *shellHeredocQueue
}

// shellSubst is a substitution of the word the parser is reading: the bytes
// between its delimiters, which hold a command line of their own.
type shellSubst struct {
	from, to int
}

// shellHeredocQueue holds the here-document bodies a line has promised: a
// body starts on the line after the one its operator was written on, so the
// queue is filled while the line is read and emptied when that line ends.
// Every parser of one source line shares one queue.
type shellHeredocQueue struct {
	pending []shellHeredoc
}

// shellHeredoc is one here-document of that queue: its delimiter word with
// the quotes removed, and whether it is the <<- form whose body may be
// indented with tabs.
type shellHeredoc struct {
	delim string
	dash  bool
}

// shellStage is one stage of a pipeline as the parser reads it: the command,
// whether there was one at all, and the offset one past its last byte.
type shellStage struct {
	cmd   shellCmd
	found bool
	end   int
}

// closingWords are the reserved words that end the list they close, and the
// ones a list refuses where nothing is open for them. They count only unquoted,
// at the position of a command's first word; what stands between quotes is a
// command name.
func closingWords(word string) bool {
	switch word {
	case "do", "done", "then", "elif", "else", "fi", "}":
		return true
	}
	return false
}

// The lists a compound command hands to parseList, and what each one stops at.
var (
	noStops   = []string{}
	stopDo    = []string{"do"}
	stopDone  = []string{"done"}
	stopThen  = []string{"then", "elif", "else", "fi"}
	stopBody  = []string{"then", "elif", "else", "fi", "done"}
	stopFi    = []string{"fi"}
	stopBrace = []string{"}"}
	stopParen = []string{")"}
)

// redirOps are the redirection operators, longest first, so that ">>" wins
// over ">" and "&>>" over "&>".
var redirOps = []string{"<<-", "<<<", "&>>", ">>", ">&", "<&", "<<", "<>", ">|", "&>", ">", "<"}

// atEnd reports whether this parser has read every byte of its range.
func (p *shellParser) atEnd() bool { return p.pos >= p.stop }

// peek is the byte the parser stands on, 0 at the end of its range.
func (p *shellParser) peek() byte {
	if p.atEnd() {
		return 0
	}
	return p.src[p.pos]
}

// at reports the byte at an offset, 0 past the end of the range.
func (p *shellParser) at(i int) byte {
	if i < 0 || i >= p.stop {
		return 0
	}
	return p.src[i]
}

// has reports whether the operator it is given is written at an offset.
func (p *shellParser) has(i int, s string) bool {
	return i+len(s) <= p.stop && p.src[i:i+len(s)] == s
}

// cannotSplit says what the splitter will not guess, with the offset it gave
// up at.
func (p *shellParser) cannotSplit(what string) error {
	return fmt.Errorf("splitShell: %s at offset %d", what, p.pos)
}

// tooDeep refuses a line that nests past maxShellNesting.
func (p *shellParser) tooDeep() error {
	return fmt.Errorf("splitShell: nesting deeper than %d at offset %d", maxShellNesting, p.pos)
}

// isBlank reports a character that separates words without ending the line.
func isBlank(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\f' || c == '\v'
}

// isWordChar reports a byte that continues a word: no blank, no operator and
// no newline, which a shell reads as the end of a command.
func isWordChar(c byte) bool {
	switch c {
	case ' ', '\t', '\r', '\f', '\v', '\n', '&', '|', ';', '(', ')', '<', '>':
		return false
	}
	return true
}

// sortedCmds hands the commands back in the order they start.
func (p *shellParser) sortedCmds() []shellCmd {
	cmds := p.cmds
	for i := 1; i < len(cmds); i++ {
		for j := i; j > 0 && cmds[j].Start < cmds[j-1].Start; j-- {
			cmds[j], cmds[j-1] = cmds[j-1], cmds[j]
		}
	}
	return cmds
}

// numberedPipes hands the pipelines back in the order they start, after giving
// every command the number of its pipeline in that order.
func (p *shellParser) numberedPipes() []shellPipe {
	if len(p.pipes) == 0 {
		return nil
	}
	order := make([]int, len(p.pipes))
	for i := range order {
		order[i] = i
	}
	for i := 1; i < len(order); i++ {
		for j := i; j > 0 && p.pipes[order[j]].Start < p.pipes[order[j-1]].Start; j-- {
			order[j], order[j-1] = order[j-1], order[j]
		}
	}
	number := make([]int, len(p.pipes)) // the number each pipeline gets in that order
	for i, old := range order {
		number[old] = i
	}
	for i := range p.cmds {
		p.cmds[i].Pipe = number[p.cmds[i].Pipe]
	}
	out := make([]shellPipe, len(p.pipes))
	for i, old := range order {
		out[i] = p.pipes[old]
	}
	p.pipes = out
	return out
}

// adopt takes over the pipelines and the commands a deeper parser found, which
// were numbered against that parser's own pipelines.
func (p *shellParser) adopt(q *shellParser) {
	base := len(p.pipes)
	p.pipes = append(p.pipes, q.pipes...)
	for _, c := range q.cmds {
		c.Pipe += base
		p.cmds = append(p.cmds, c)
	}
}

// inner returns the parser of a list that sits inside this one: in the same
// source, one level deeper, with the flags the construct gives it.
func (p *shellParser) inner(loop, subst bool) (*shellParser, error) {
	if p.depth+1 > maxShellNesting {
		return nil, p.tooDeep()
	}
	return &shellParser{
		src:     p.src,
		stop:    p.stop,
		pos:     p.pos,
		depth:   p.depth + 1,
		loop:    p.loop || loop,
		subst:   p.subst || subst,
		heredoc: p.heredoc,
	}, nil
}

// parseInnerList reads the list of a compound command with a parser of its own
// and leaves the position on the byte it stopped at.
func (p *shellParser) parseInnerList(stops []string, loop, subst bool) (string, error) {
	q, err := p.inner(loop, subst)
	if err != nil {
		return "", err
	}
	word, err := q.parseList(stops)
	if err != nil {
		return "", err
	}
	p.pos = q.pos
	p.adopt(q)
	return word, nil
}

// skipBlanks walks over blanks, line continuations, comments and newlines,
// skipping the body of every here-document whose line has just ended.
func (p *shellParser) skipBlanks() {
	for !p.atEnd() {
		switch c := p.src[p.pos]; {
		case isBlank(c):
			p.pos++
		case c == '\\':
			if p.at(p.pos+1) == '\n' {
				p.pos += 2 // a line continuation: the line does not end here
				continue
			}
			return
		case c == '#':
			p.skipLine()
		case c == '\n':
			p.pos++
			p.takeHeredocs()
		default:
			return
		}
	}
}

// skipLine walks over a comment to the newline that ends its line (which it
// leaves to be read: the here-document bodies that line promised start after
// it), or to the end of the range.
func (p *shellParser) skipLine() {
	if i := strings.IndexByte(p.src[p.pos:p.stop], '\n'); i >= 0 {
		p.pos += i
		return
	}
	p.pos = p.stop
}

// skipSpacesAndComment walks over blanks, line continuations and a comment
// that ends the line, but not over the newline.
func (p *shellParser) skipSpacesAndComment() {
	p.skipSpaces()
	if p.peek() == '#' {
		p.skipLine()
	}
}

// takeHeredocs skips the bodies of the here-documents the line that just ended
// promised, in the order they were written. A body whose delimiter never comes
// runs to the end of the input, as it does in a shell; what is not read cannot
// become a command.
func (p *shellParser) takeHeredocs() {
	for _, h := range p.heredoc.pending {
		p.skipHeredocBody(h)
	}
	p.heredoc.pending = nil
}

// skipHeredocBody walks over the lines of one body, until the line that is the
// delimiter. The body is never parsed: no quote, no pipe and no command
// substitution inside it means anything.
func (p *shellParser) skipHeredocBody(h shellHeredoc) {
	for p.pos < p.stop {
		begin := p.pos
		for p.pos < p.stop && p.src[p.pos] != '\n' {
			p.pos++
		}
		line := p.src[begin:p.pos]
		if h.dash {
			line = strings.TrimLeft(line, "\t")
		}
		if p.pos < p.stop {
			p.pos++
		}
		if line == h.delim {
			return
		}
	}
}

// redirOpAt is the redirection operator written at an offset, "" when the byte
// there starts none.
func (p *shellParser) redirOpAt(i int) string {
	for _, op := range redirOps {
		if p.has(i, op) {
			return op
		}
	}
	return ""
}

// isProcessSubst reports whether the parser stands on a "<(…" or ">(" that
// belongs to a word, and not on a redirection.
func (p *shellParser) isProcessSubst() bool {
	return (p.peek() == '<' || p.peek() == '>') && p.at(p.pos+1) == '('
}

// skipSeparator walks over the control operator that ends a command — && , || ,
// ; , & and a newline — and reports whether there was one. It tells "&>" and
// "&>>" from the "&" of "a & b", which is what makes "hauntty list &>/dev/null"
// one command and "hauntty list & f" two. A double semicolon belongs to a case
// statement, which is not split at all, so it is no separator here.
func (p *shellParser) skipSeparator() bool {
	switch {
	case p.atEnd():
		return false
	case p.peek() == '\n':
		p.pos++
		p.takeHeredocs()
		return true
	case p.has(p.pos, "&&") || p.has(p.pos, "||"):
		p.pos += 2
		return true
	case p.peek() == ';':
		p.pos++
		return true
	case p.peek() == '&' && p.redirOpAt(p.pos) == "":
		p.pos++
		return true
	}
	return false
}

// wordBreak reports whether an offset is the end of the source or a character
// that ends a word, which is what tells the reserved word "time" from a word
// that only starts with those four letters.
func (p *shellParser) wordBreak(i int) bool {
	if i >= p.stop {
		return true
	}
	return !isWordChar(p.src[i])
}

// scanWord reads the word the parser stands on and returns it without moving
// the position, together with the offset one past it. An empty Text means no
// word is there: an operator, a blank or the end of the line.
//
// The Text of a word is what the shell keeps of it: the quotes gone, a
// backslash escape applied, a line continuation dropped. A $name, a ${…}, a
// $((…)), a $(…), a `…` and a <(…) or >(…) stay in the Text exactly as they
// were written, their own quotes included, because what they expand to is not
// known until the line runs. Their commands are parsed apart, by a parser one
// level deeper, so that a hauntty call inside one is still found.
func (p *shellParser) scanWord() (shellWord, int, error) {
	pos, text := p.pos, strings.Builder{}
	for pos < p.stop {
		c := p.src[pos]
		var (
			n   int
			err error
		)
		switch {
		case isBlank(c) || c == '\n' || c == '|' || c == ';' || c == '&' || c == '(' || c == ')':
			goto done
		case c == '#' && pos == p.pos:
			// A word that opens with # is not a word: the rest of the line is a
			// comment, and nothing in it is a command. A look at a word never
			// moves the parser, so the comment is left to skipBlanks.
			goto done
		case (c == '<' || c == '>') && p.at(pos+1) != '(':
			goto done // a redirection ends the word
		case c == '\\':
			if pos+1 >= p.stop {
				return shellWord{}, 0, p.cannotSplitAt("a word that ends in a backslash", pos)
			}
			if p.src[pos+1] != '\n' {
				text.WriteByte(p.src[pos+1]) // an escape: the character itself
			}
			pos += 2 // a line continuation only leaves the text shorter
			continue
		case c == '\'':
			end := strings.IndexByte(p.src[pos+1:p.stop], '\'')
			if end < 0 {
				return shellWord{}, 0, p.cannotSplitAt("an unterminated '", pos)
			}
			text.WriteString(p.src[pos+1 : pos+1+end]) // a single quote is literal
			pos += end + 2
		case c == '"':
			n, err = p.readDoubleQuoted(pos, &text)
		case c == '$' && p.at(pos+1) == '\'':
			n, err = p.readANSIC(pos, &text)
		case c == '$' && p.has(pos+1, "(("):
			n, err = p.readArithmetic(pos, &text)
		case c == '$' && p.at(pos+1) == '(':
			n, err = p.readSubstitution(pos, 2, &text)
		case c == '$' && p.at(pos+1) == '{':
			m := p.matchByte(pos+1, '{', '}')
			if m < 0 {
				return shellWord{}, 0, p.cannotSplitAt("an unterminated ${", pos)
			}
			text.WriteString(p.src[pos : m+1])
			n = m + 1 - pos
		case c == '`':
			n, err = p.readBackquotes(pos, &text)
		case (c == '<' || c == '>') && pos == p.pos && p.at(pos+1) == '(':
			n, err = p.readSubstitution(pos, 2, &text) // a process substitution opens a word
		default:
			text.WriteByte(c)
			pos++
			continue
		}
		if err != nil {
			return shellWord{}, 0, err
		}
		pos += n
	}
done:
	raw := p.src[p.pos:pos]
	if raw == "" {
		return shellWord{}, pos, nil
	}
	return shellWord{Text: text.String(), Raw: raw}, pos, nil
}

// readDoubleQuoted reads a double-quoted part of a word from the quote it
// opens with: a backslash keeps the character after it only before ", $, a
// backquote and another backslash, and a $(…) or a `…` inside is still a
// command substitution. The quotes stay out of the text. It returns how many
// bytes of the source it read.
func (p *shellParser) readDoubleQuoted(at int, text *strings.Builder) (int, error) {
	pos := at + 1
	for pos < p.stop {
		c := p.src[pos]
		switch {
		case c == '"':
			return pos + 1 - at, nil // its closing quote is removed with the first
		case c == '\\':
			if pos+1 >= p.stop {
				return 0, p.cannotSplitAt("an unterminated \"", pos)
			}
			if !strings.ContainsRune("\"\\$`", rune(p.src[pos+1])) {
				text.WriteByte('\\')
			}
			text.WriteByte(p.src[pos+1])
			pos += 2
		case c == '$' && p.has(pos+1, "(("):
			n, err := p.readArithmetic(pos, text) // arithmetic, not a command
			if err != nil {
				return 0, err
			}
			pos += n
		case c == '$' && p.at(pos+1) == '(':
			n, err := p.readSubstitution(pos, 2, text)
			if err != nil {
				return 0, err
			}
			pos += n
		case c == '`':
			n, err := p.readBackquotes(pos, text)
			if err != nil {
				return 0, err
			}
			pos += n
		default:
			text.WriteByte(c)
			pos++
		}
	}
	return 0, p.cannotSplitAt("an unterminated \"", at)
}

// readANSIC reads a $'…' quoted part of a word: \', \" and \\ stand for the
// character itself, \n and \t for a newline and a tab, and any other escape
// stays the two characters it is written as.
func (p *shellParser) readANSIC(at int, text *strings.Builder) (int, error) {
	pos := at + 2
	for pos < p.stop {
		switch p.src[pos] {
		case '\'':
			return pos + 1 - at, nil
		case '\\':
			if pos+1 >= p.stop {
				return 0, p.cannotSplitAt("an unterminated $'", pos)
			}
			switch c := p.src[pos+1]; c {
			case '\'', '"', '\\':
				text.WriteByte(c)
			case 'n':
				text.WriteByte('\n')
			case 't':
				text.WriteByte('\t')
			default:
				text.WriteByte('\\')
				text.WriteByte(c)
			}
			pos += 2
		default:
			text.WriteByte(p.src[pos])
			pos++
		}
	}
	return 0, p.cannotSplitAt("an unterminated $'", at)
}

// readBackquotes reads a `…` command substitution from the backquote it opens
// with. Its text stays in the word as it was written and its commands are
// parsed apart.
func (p *shellParser) readBackquotes(at int, text *strings.Builder) (int, error) {
	pos := at + 1
	for pos < p.stop {
		switch p.src[pos] {
		case '\\':
			if pos+1 >= p.stop {
				return 0, p.cannotSplitAt("an unterminated `", pos)
			}
			pos += 2
		case '`':
			text.WriteString(p.src[at : pos+1])
			p.noteSubstitution(at+1, pos)
			return pos + 1 - at, nil
		default:
			pos++
		}
	}
	return 0, p.cannotSplitAt("an unterminated `", at)
}

// readSubstitution reads a $(…), <(… or >(… from the byte it opens with, up to
// the ) that closes it. Its text stays in the word exactly as written, and its
// commands are parsed apart.
func (p *shellParser) readSubstitution(at, skip int, text *strings.Builder) (int, error) {
	end := p.matchByte(at+skip-1, '(', ')')
	if end < 0 {
		what := "$("
		if p.src[at] != '$' {
			what = string(p.src[at]) + "("
		}
		return 0, p.cannotSplitAt("an unterminated "+what, at)
	}
	text.WriteString(p.src[at : end+1])
	p.noteSubstitution(at+skip, end)
	return end + 1 - at, nil
}

// readArithmetic reads a $((…)) and keeps it in the word exactly as written:
// what stands between its parentheses is arithmetic, never a command.
func (p *shellParser) readArithmetic(at int, text *strings.Builder) (int, error) {
	end := p.matchByte(at+2, '(', ')')
	if end < 0 {
		return 0, p.cannotSplitAt("an unterminated $((", at)
	}
	if p.at(end+1) != ')' {
		return 0, p.cannotSplitAt("a $(( that does not close with ))", at)
	}
	text.WriteString(p.src[at : end+2])
	return end + 2 - at, nil
}

// noteSubstitution records a substitution the word being scanned holds: its
// bytes are a command line of their own, but they are only read once the word
// itself has been read. A word is looked at more often than it is taken, and a
// substitution read on a look would be found twice.
func (p *shellParser) noteSubstitution(from, to int) {
	p.jobs = append(p.jobs, shellSubst{from: from, to: to})
}

// parseWord reads the word the parser stands on together with the commands
// inside its substitutions: the words a command is made of are read with this,
// so that a hauntty call written inside a $(…) is found. A word that is only
// looked at is read with scanWord, which leaves what is between its
// substitutions to whoever reads the word for real.
func (p *shellParser) parseWord() (shellWord, int, error) {
	p.jobs = nil
	word, end, err := p.scanWord()
	if err != nil {
		return word, end, err
	}
	for _, s := range p.jobs {
		if err := p.parseSubstitution(s.from, s.to); err != nil {
			return word, end, err
		}
	}
	p.jobs = nil
	return word, end, nil
}

// parseSubstitution reads the bytes of a substitution as a command line of its
// own, one level deeper and marked as substituted, and takes over what it finds.
// The offsets it reports stay offsets in the whole source.
func (p *shellParser) parseSubstitution(from, to int) error {
	q, err := p.inner(false, true)
	if err != nil {
		return err
	}
	q.pos, q.stop = from, to
	if _, err := q.parseList(noStops); err != nil {
		return err
	}
	p.adopt(q)
	return nil
}

// matchByte walks from an opening byte to the one that closes it, counting
// nesting and walking over quoted text, backquote pairs and the other
// substitutions. It returns -1 when the range ends before the closing byte.
func (p *shellParser) matchByte(at int, open, close byte) int {
	depth := 0
	for i := at; i < p.stop; {
		c := p.src[i]
		switch c {
		case '\\':
			if i+1 >= p.stop {
				return -1
			}
			i += 2
			continue
		case '\'':
			end := strings.IndexByte(p.src[i+1:p.stop], '\'')
			if end < 0 {
				return -1
			}
			i += end + 2
			continue
		case '"':
			j := i + 1
			for j < p.stop {
				if p.src[j] == '\\' {
					j += 2
					continue
				}
				if p.src[j] == '"' {
					break
				}
				j++
			}
			i = j + 1
			continue
		case '`':
			j := i + 1
			for j < p.stop && p.src[j] != '`' {
				if p.src[j] == '\\' {
					j++
				}
				j++
			}
			i = j + 1
			continue
		}
		switch c {
		case open:
			depth++
		case close:
			if depth--; depth == 0 {
				return i
			}
		}
		i++
	}
	return -1
}

// isStop reports whether a word is one the list the parser is reading ends at.
func isStop(stops []string, word string) bool {
	for _, s := range stops {
		if word == s {
			return true
		}
	}
	return false
}

// atWord reports whether the parser stands on a reserved word written without
// quotes: the same letters between quotes are a command name, never syntax.
func (p *shellParser) atWord(word string) bool {
	return p.has(p.pos, word) && p.wordBreak(p.pos+len(word))
}

// skipSpaces walks over blanks and line continuations, but not over a newline:
// the redirections of a compound command are written on the line its closing
// word is on.
func (p *shellParser) skipSpaces() {
	for !p.atEnd() {
		switch c := p.src[p.pos]; {
		case isBlank(c):
			p.pos++
		case c == '\\' && p.at(p.pos+1) == '\n':
			p.pos += 2
		default:
			return
		}
	}
}

// expect walks over the reserved word it is told, and over the control operator
// a shell requires before it, and refuses the line with the message it is given
// when anything else stands there.
func (p *shellParser) expect(word, what string) error {
	if err := p.skipSeparators(); err != nil {
		return err
	}
	got, end, err := p.scanWord()
	if err != nil {
		return err
	}
	if got.Text != word || !p.atWord(word) {
		return p.cannotSplit(what)
	}
	p.pos = end
	return nil
}

// expectClose walks over the byte that closes a group and refuses the line with
// the message it is given when anything else stands there.
func (p *shellParser) expectClose(c byte, what string) error {
	p.skipBlanks()
	if p.peek() != c {
		return p.cannotSplit(what)
	}
	p.pos++
	return nil
}

// parseList reads pipelines until it reaches one of the reserved words the
// caller named or the end of what it may read, and hands that word back ("" at
// the end). The caller knows which closing word it is owed and what to make of
// the commands in between.
func (p *shellParser) parseList(stops []string) (string, error) {
	for {
		p.skipBlanks()
		if p.atEnd() {
			return "", nil
		}
		if p.peek() == ')' {
			if isStop(stops, ")") {
				return ")", nil
			}
			return "", p.cannotSplit("a ) where nothing is open for it")
		}
		if p.peek() == ';' || p.peek() == '|' || (p.peek() == '&' && p.redirOpAt(p.pos) == "") {
			return "", p.cannotSplit("an operator with no command before it")
		}
		word, _, err := p.scanWord()
		if err != nil {
			return "", err
		}
		if word.Text != "" && p.has(p.pos, word.Text) && closingWords(word.Text) {
			if isStop(stops, word.Text) {
				return word.Text, nil
			}
			return "", p.cannotSplit("a " + word.Text + " where nothing is open for it")
		}
		if err := p.parsePipeline(); err != nil {
			return "", err
		}
		p.skipSpacesAndComment()
		if p.atEnd() {
			return "", nil
		}
		if p.peek() == ')' || p.atListEnd(stops) {
			continue // the head of the loop says whether this ) is owed here
		}
		if !p.skipSeparator() {
			return "", p.cannotSplit("two commands with no | ; && or newline between them")
		}
	}
}

// skipSeparators walks over the control operator that may stand between a
// command and the reserved word that closes it, and over the here-document
// bodies the line it ends has promised. A pipe operator is not one of them.
func (p *shellParser) skipSeparators() error {
	p.skipSpaces()
	switch p.peek() {
	case '|':
		return p.cannotSplit("a pipeline that ends at a pipe operator")
	case '&':
		if p.redirOpAt(p.pos) != "" {
			return p.cannotSplit("a redirection operator with no command before it")
		}
		p.pos++
	case ';':
		p.pos++
	case '\n':
		p.pos++
		p.takeHeredocs()
	}
	p.skipSpaces()
	return nil
}

// atPipe walks over what may stand between two stages of a pipeline — blanks,
// comments, continuations and newlines — and reports the offset past a pipe
// operator that joins them. Where no pipe comes, the position and the
// here-documents go back to where they were: the newline such a search walked
// over separates this command from the next one, it does not join two stages.
func (p *shellParser) atPipe() (int, bool) {
	mark, promised := p.pos, p.heredoc.pending
	p.skipBlanks()
	if p.peek() != '|' || p.has(p.pos, "||") {
		p.pos, p.heredoc.pending = mark, promised
		return 0, false
	}
	return p.pos, true
}

// atListEnd reports whether the parser stands on a word that ends the list: a
// word it was told to stop at, or a reserved word the head of the loop will
// take from there.
func (p *shellParser) atListEnd(stops []string) bool {
	word, _, err := p.scanWord()
	if err != nil || word.Text == "" || !p.has(p.pos, word.Text) {
		return false
	}
	return closingWords(word.Text) || isStop(stops, word.Text)
}

// parsePipeline reads the stages a | or a |& joins and records them as one
// pipeline. Its stages are kept until the pipeline itself is known, because
// the commands of a nested pipeline were numbered before it.
func (p *shellParser) parsePipeline() error {
	if err := p.skipPipelinePrefix(); err != nil {
		return err
	}
	var (
		stages     []shellCmd
		start, end = -1, p.pos
	)
	for {
		st, err := p.parseStage()
		if err != nil {
			return err
		}
		if !st.found {
			break
		}
		if start < 0 {
			start = st.cmd.Start
		}
		st.cmd.Stage = len(stages)
		stages = append(stages, st.cmd)
		end = st.end
		at, joined := p.atPipe()
		if !joined {
			break
		}
		p.pos = at + 1 // the pipe itself; a |& sends standard error as well
		if p.peek() == '&' {
			p.pos++
		}
	}
	if len(stages) == 0 {
		return nil
	}
	for end > start && (isBlank(p.src[end-1]) || p.src[end-1] == '\n') {
		end-- // what follows the last stage is not part of it
	}
	pipe := len(p.pipes)
	p.pipes = append(p.pipes, shellPipe{Start: start, End: end})
	for _, c := range stages {
		c.Pipe = pipe
		p.cmds = append(p.cmds, c)
	}
	return nil
}

// skipPipelinePrefix walks over the reserved words that stand in front of a
// whole pipeline and are not words of it: ! and time, the latter possibly
// followed by its -p.
func (p *shellParser) skipPipelinePrefix() error {
	for {
		p.skipBlanks()
		if p.atWord("!") {
			p.pos += len("!")
			continue
		}
		if p.atWord("time") {
			p.pos += len("time")
			p.skipBlanks()
			if p.atWord("-p") {
				p.pos += len("-p")
			}
			continue
		}
		return nil
	}
}

// parseStage reads one stage of a pipeline: a compound command, which is a
// stage of its own, or a simple command. found is false when the stage is not
// there at all, which is how a pipeline and a list learn that it ends here.
func (p *shellParser) parseStage() (shellStage, error) {
	p.skipBlanks()
	if p.atEnd() {
		return shellStage{}, nil
	}
	switch c := p.src[p.pos]; {
	case c == ')' || c == ';' || c == '|':
		return shellStage{}, nil
	case c == '&' && p.redirOpAt(p.pos) == "":
		return shellStage{}, nil
	case c == '(':
		if p.at(p.pos+1) == '(' {
			// (( … )) is arithmetic: what stands inside it is an expression, not
			// a subshell, and the splitter does not read expressions.
			return shellStage{}, p.cannotSplit("an arithmetic expression at command position")
		}
		return p.parseSubshell()
	}
	word, _, err := p.scanWord()
	if err != nil {
		return shellStage{}, err
	}
	switch {
	case word.Text == "":
		if p.redirOpAt(p.pos) != "" || p.isProcessSubst() {
			return p.parseSimple() // a command may open with a redirection
		}
		return shellStage{}, nil
	case p.has(p.pos, word.Text) && closingWords(word.Text):
		return shellStage{}, nil // the word that closes the list, not a stage
	case word.Text == "for" && p.atWord("for"):
		return p.parseFor()
	case word.Text == "while" && p.atWord("while"):
		return p.parseLoop("while")
	case word.Text == "until" && p.atWord("until"):
		return p.parseLoop("until")
	case word.Text == "if" && p.atWord("if"):
		return p.parseIf()
	case word.Text == "{" && p.atWord("{"):
		return p.parseBrace()
	}
	return p.parseSimple()
}

// parseSimple reads a simple command: the words and the assignments a shell
// would hand to a command, and the redirections written among them, in the
// order they were written. A command that opens with case, select, function or
// coproc, or with an arithmetic expression, is not one it can read.
func (p *shellParser) parseSimple() (shellStage, error) {
	cmd := shellCmd{Subst: p.subst, Loop: p.loop}
	end, started := 0, false
	for {
		// A simple command ends at the end of its line: only a control operator
		// or a line continuation carries it on, and those are read further up.
		p.skipSpaces()
		if p.atEnd() {
			break
		}
		fd, at, digits := p.fdAt(p.pos)
		if !digits {
			at, fd = p.pos, -1
		}
		if p.redirOpAt(at) != "" && !p.isProcessSubst() {
			if !started {
				cmd.Start, started = p.pos, true
			}
			p.pos = at
			r, err := p.parseRedirection(fd)
			if err != nil {
				return shellStage{}, err
			}
			cmd.Redirs = append(cmd.Redirs, r)
			end = p.pos
			continue
		}
		word, next, err := p.parseWord()
		if err != nil {
			return shellStage{}, err
		}
		if word.Raw == "" {
			if p.peek() == '(' {
				if started {
					return shellStage{}, p.cannotSplit("a function definition")
				}
				return shellStage{}, p.cannotSplit("a ( where no subshell is open for it")
			}
			break // the end of the command: a separator, a comment or the end
		}
		if !started {
			cmd.Start, started = p.pos, true
			if isRefusedCommand(word.Text) {
				return shellStage{}, p.cannotSplit("a " + word.Text + " at command position")
			}
		}
		cmd.Words = append(cmd.Words, word)
		p.pos, end = next, next
	}
	if !started {
		return shellStage{}, nil
	}
	return shellStage{cmd: cmd, found: true, end: end}, nil
}

// isRefusedCommand reports the first word of a command whose body the splitter
// does not read: a case, a select, a function definition or a coprocess. A
// command that starts with one of them is not split at all.
func isRefusedCommand(word string) bool {
	switch word {
	case "case", "select", "function", "coproc":
		return true
	}
	return false
}

// fdAt reads the descriptor number written at an offset: the digits that stand
// right before a redirection operator, as the 2 of 2>&1 does. It reports false
// when the digits there are a word of their own.
func (p *shellParser) fdAt(i int) (fd, end int, ok bool) {
	j := i
	for j < p.stop && p.src[j] >= '0' && p.src[j] <= '9' {
		j++
	}
	if j == i || j >= p.stop || p.redirOpAt(j) == "" {
		return -1, i, false
	}
	fd = 0
	for _, c := range []byte(p.src[i:j]) {
		fd = fd*10 + int(c-'0')
		if fd > 1<<20 {
			return -1, i, false // a number that big is not a descriptor
		}
	}
	return fd, j, true
}

// parseRedirection reads one redirection from the operator it stands on, which
// the descriptor number may already have been taken from. The word it points at
// may be glued to the operator, as in >/dev/null and 2>&1.
func (p *shellParser) parseRedirection(fd int) (shellRedir, error) {
	r := shellRedir{Fd: fd, Op: p.redirOpAt(p.pos)}
	p.pos += len(r.Op)
	target, err := p.redirTarget()
	if err != nil {
		return r, err
	}
	r.Target = target
	if r.Op == "<<" || r.Op == "<<-" {
		// The body starts on the next line, so it waits its turn here.
		p.heredoc.pending = append(p.heredoc.pending, shellHeredoc{delim: target, dash: r.Op == "<<-"})
	}
	return r, nil
}

// redirTarget reads the word a redirection points at, glued to the operator or
// set apart by a blank, and refuses a redirection with no word after it.
func (p *shellParser) redirTarget() (string, error) {
	word, end, err := p.parseWord()
	if err != nil {
		return "", err
	}
	if word.Raw == "" {
		p.skipSpaces() // the word is on the operator's line: a newline ends the command
		word, end, err = p.parseWord()
		if err != nil {
			return "", err
		}
	}
	if word.Raw == "" {
		return "", p.cannotSplit("a redirection with no word after it")
	}
	p.pos = end
	return word.Text, nil
}

// trailingRedirs reads the redirections written after the word that closes a
// compound command, as the < hosts of done < hosts and the > f of } > f are,
// and hands back the offset one past the last of them.
func (p *shellParser) trailingRedirs() ([]shellRedir, int, error) {
	var redirs []shellRedir
	end := p.pos
	for {
		p.skipSpaces()
		fd, at, digits := p.fdAt(p.pos)
		if !digits {
			at, fd = p.pos, -1
		} else if p.isProcessSubst() {
			break
		}
		if p.redirOpAt(at) == "" || (at == p.pos && p.isProcessSubst()) {
			break
		}
		p.pos = at
		r, err := p.parseRedirection(fd)
		if err != nil {
			return nil, end, err
		}
		redirs = append(redirs, r)
		end = p.pos
	}
	return redirs, end, nil
}

// parseFor reads for NAME [in WORD …] ; do LIST ; done. The words of the header
// are the list the loop runs over and not a command; the commands of the body
// are the ones that run in a loop.
func (p *shellParser) parseFor() (shellStage, error) {
	start := p.pos
	p.pos += len("for")
	redirs, err := p.parseLoopHeader()
	if err != nil {
		return shellStage{}, err
	}
	if err := p.expect("do", "a for loop without do"); err != nil {
		return shellStage{}, err
	}
	if _, err := p.parseInnerList(stopDone, true, false); err != nil {
		return shellStage{}, err
	}
	if err := p.expect("done", "a for loop without done"); err != nil {
		return shellStage{}, err
	}
	return p.compound("for", start, redirs)
}

// parseLoop reads while LIST ; do LIST ; done and until LIST ; do LIST ; done.
// The commands of the condition are ordinary ones, the commands of the body run
// in a loop.
func (p *shellParser) parseLoop(word string) (shellStage, error) {
	start := p.pos
	p.pos += len(word)
	if _, err := p.parseInnerList(stopDo, false, false); err != nil {
		return shellStage{}, err
	}
	if err := p.expect("do", word+" without do"); err != nil {
		return shellStage{}, err
	}
	if _, err := p.parseInnerList(stopDone, true, false); err != nil {
		return shellStage{}, err
	}
	if err := p.expect("done", word+" without done"); err != nil {
		return shellStage{}, err
	}
	return p.compound(word, start, nil)
}

// parseIf reads if LIST ; then LIST ; [elif LIST ; then LIST ;] … [else LIST ;]
// fi. Its commands are ordinary ones wherever they stand.
func (p *shellParser) parseIf() (shellStage, error) {
	start := p.pos
	p.pos += len("if")
	what := "an if without then"
ifBranches:
	for {
		word, err := p.parseInnerList(stopThen, false, false)
		if err != nil {
			return shellStage{}, err
		}
		if word != "then" {
			return shellStage{}, p.cannotSplit(what)
		}
		if err := p.expect("then", what); err != nil { // the word the list stopped at
			return shellStage{}, err
		}
		word, err = p.parseInnerList(stopBody, false, false)
		if err != nil {
			return shellStage{}, err
		}
		switch word {
		case "elif":
			what = "an elif without then"
			if err := p.expect("elif", what); err != nil {
				return shellStage{}, err
			}
			continue ifBranches
		case "else":
			if err := p.expect("else", "an else where no if is open for it"); err != nil {
				return shellStage{}, err
			}
			if _, err := p.parseInnerList(stopFi, false, false); err != nil {
				return shellStage{}, err
			}
		case "fi":
		default:
			return shellStage{}, p.cannotSplit("an if without fi")
		}
		break ifBranches
	}
	if err := p.expect("fi", "an if without fi"); err != nil {
		return shellStage{}, err
	}
	return p.compound("if", start, nil)
}

// parseBrace reads { LIST ; }, the group that runs in the shell it is written
// in.
func (p *shellParser) parseBrace() (shellStage, error) {
	start := p.pos
	p.pos += len("{")
	if _, err := p.parseInnerList(stopBrace, false, false); err != nil {
		return shellStage{}, err
	}
	if err := p.expect("}", "a { without }"); err != nil {
		return shellStage{}, err
	}
	return p.compound("{", start, nil)
}

// parseSubshell reads ( LIST ), the group that runs in a shell of its own.
func (p *shellParser) parseSubshell() (shellStage, error) {
	start := p.pos
	p.pos++
	if _, err := p.parseInnerList(stopParen, false, false); err != nil {
		return shellStage{}, err
	}
	if err := p.expectClose(')', "a ( without )"); err != nil {
		return shellStage{}, err
	}
	return p.compound("(", start, nil)
}

// compound finishes a compound command: it is a stage of the pipeline it
// stands in, with empty Words, and it takes the redirections written after the
// word that closes it.
func (p *shellParser) compound(word string, start int, redirs []shellRedir) (shellStage, error) {
	rest, end, err := p.trailingRedirs()
	if err != nil {
		return shellStage{}, err
	}
	cmd := shellCmd{
		Keyword: word,
		Redirs:  append(redirs, rest...),
		Loop:    p.loop,
		Subst:   p.subst,
		Start:   start,
	}
	return shellStage{cmd: cmd, found: true, end: end}, nil
}

// parseLoopHeader walks over the words between for and do: the name, in and the
// list it runs over. None of them is a command. An arithmetic for loop opens
// with ( ( and is refused, as a function definition is.
func (p *shellParser) parseLoopHeader() ([]shellRedir, error) {
	var redirs []shellRedir
	for {
		p.skipBlanks()
		if p.atEnd() {
			return redirs, nil
		}
		switch p.peek() {
		case '(':
			return nil, p.cannotSplit("an arithmetic for loop")
		case ')':
			return nil, p.cannotSplit("a ) where nothing is open for it")
		}
		fd, at, digits := p.fdAt(p.pos)
		if !digits {
			at, fd = p.pos, -1
		}
		if p.redirOpAt(at) != "" && !p.isProcessSubst() {
			p.pos = at
			r, err := p.parseRedirection(fd)
			if err != nil {
				return nil, err
			}
			redirs = append(redirs, r)
			continue
		}
		word, end, err := p.parseWord()
		if err != nil {
			return nil, err
		}
		if word.Raw == "" || closingWords(word.Text) {
			return redirs, nil // a comment, a separator or the do the header ends at
		}
		p.pos = end
	}
}

// cannotSplitAt is cannotSplit for the offset the trouble is at, which is not
// always the one the parser stands on.
func (p *shellParser) cannotSplitAt(what string, at int) error {
	return fmt.Errorf("splitShell: %s at offset %d", what, at)
}
