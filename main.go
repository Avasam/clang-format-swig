package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// version is set by goreleaser via -ldflags "-X main.version=..."
var version = "dev"

// Matches the placeholder lines we inject, allowing clang-format to add leading
// indentation without breaking the round-trip back to the original directive.
// The optional group captures the dummy brace line that follows the placeholder
// of a block-opening directive (see opensBlock).
var placeholderRe = regexp.MustCompile(`[ \t]*#pragma SWIG_([0-9A-F]+)_(\d+)(\n[ \t]*\{)?`)

// Matches the line opening a literal block of module initialization code.
var initBlockRe = regexp.MustCompile(`^[ \t]*%init[ \t]*%\{[ \t]*$`)

// Matches the line opening a literal block of documentation text.
var textBlockRe = regexp.MustCompile(`^[ \t]*%text[ \t]*%\{`)

// Matches the string literals, character literals and comments of C code.
var literalOrCommentRe = regexp.MustCompile(`"(?:\\.|[^"\\\n])*"|'(?:\\.|[^'\\\n])*'|//[^\n]*|/\*(?s:.*?)\*/`)

const usage = `Usage: clang-format-swig [OPTIONS] FILE...

Format SWIG (.i) files in place using clang-format. Lines starting with %
(SWIG directives) are preserved verbatim while the surrounding C/C++ is
formatted normally. Honors the nearest .clang-format config.

Options:
  --check     Exit non-zero if any file would be reformatted; do not write
  --version   Print version and exit
  --help      Show this help

Exit status: 0 if nothing changed, 1 if any file was (or would be) reformatted.`

func makeTag() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return strings.ToUpper(hex.EncodeToString(b[:]))
}

// opensBlock reports whether a directive line ends with a C brace that opens a
// block closed later by a plain "}" line, such as "%typemap(in) int {" or
// "%extend Foo {". The "%{" literal-code delimiter does not count: its content
// is top-level code, except for "%init %{" (see opensInitBlock).
func opensBlock(directive string) bool {
	trimmed := strings.TrimRight(directive, " \t")
	return strings.HasSuffix(trimmed, "{") && !strings.HasSuffix(trimmed, "%{")
}

// literalBlockCloseLine returns the index of the "%}" line closing a literal
// block opened at lines[start], or -1 if none is found or if "%}" appears
// first on a content line instead of starting its own line.
func literalBlockCloseLine(lines []string, start int) int {
	for i := start + 1; i < len(lines); i++ {
		if strings.Contains(lines[i], "%}") {
			if closesLiteralBlock(lines[i]) {
				return i
			}
			return -1
		}
	}
	return -1
}

// opensInitBlock reports whether lines[i] is an "%init %{" line whose block is
// closed by a "%}" line. SWIG copies the content of that block into the module
// initialization function, so it is a function body rather than top-level code.
func opensInitBlock(lines []string, i int) bool {
	return initBlockRe.MatchString(lines[i]) && literalBlockCloseLine(lines, i) != -1
}

func closesLiteralBlock(line string) bool {
	return strings.HasPrefix(strings.TrimLeft(line, " \t"), "%}")
}

// continuesDirective reports whether a directive line continues onto the next
// line, as in a type list split across lines:
//
//	%typemap(python,freearg) Foo *INPUT,
//	                         Foo *INPUT_NULLOK
//
// A comma in a trailing "//" comment does not count.
func continuesDirective(line string) bool {
	if i := strings.Index(line, "//"); i >= 0 {
		line = line[:i]
	}
	return strings.HasSuffix(strings.TrimRight(line, " \t"), ",")
}

// closingParenLine returns the index of the line closing the parentheses left
// open by lines[start:end+1], as in a renamed declaration:
//
//	%name(Foo) int MyFoo(
//	    int a, // First parameter
//	    int b
//	);
//
// It returns end if they are balanced, or if they are still open at the next
// directive. Parentheses in literals and comments do not count.
func closingParenLine(lines []string, start, end int) int {
	stop := end + 1
	for stop < len(lines) && !isDirective(lines[stop]) {
		stop++
	}
	code := literalOrCommentRe.ReplaceAllStringFunc(
		strings.Join(lines[start:stop], "\n"),
		func(match string) string { return strings.Repeat("\n", strings.Count(match, "\n")) },
	)
	depth := 0
	for i, line := range strings.Split(code, "\n") {
		depth += strings.Count(line, "(") - strings.Count(line, ")")
		if start+i >= end && depth <= 0 {
			return start + i
		}
	}
	return end
}

// directiveEnd returns the index of the last line of the directive starting at
// lines[start], continuation lines and "%text %{ ... %}" blocks included.
func directiveEnd(lines []string, start int) int {
	if loc := textBlockRe.FindStringIndex(lines[start]); loc != nil {
		if strings.Contains(lines[start][loc[1]:], "%}") {
			return start
		}
		if end := literalBlockCloseLine(lines, start); end != -1 {
			return end
		}
		return start
	}
	end := start
	for {
		next := end
		for continuesDirective(lines[next]) && next+1 < len(lines) {
			next++
		}
		next = closingParenLine(lines, start, next)
		if next == end {
			return end
		}
		end = next
	}
}

func isDirective(line string) bool {
	return strings.HasPrefix(strings.TrimLeft(line, " \t"), "%")
}

// injectPlaceholders replaces every %-directive with a #pragma placeholder
// that clang-format preserves verbatim and that has no effect on brace depth.
// A directive spans its continuation lines (see directiveEnd): they are
// not complete C code, and clang-format would misparse the code around them.
// A directive that opens a block also gets a dummy "{" line after its
// placeholder, so clang-format sees a balanced block and indents its body.
// The body of an "%init %{" block has no brace of its own at either end, so it
// gets a dummy "{" and "}" pair. Marker pragmas next to the braces identify them
// for removal, and keep clang-format from joining them with the body.
func injectPlaceholders(content, tag string) (string, []string) {
	lines := strings.Split(content, "\n")
	out := make([]string, 0, len(lines))
	var directives []string
	inInitBlock := false

	for i := 0; i < len(lines); i++ {
		directive := lines[i]
		if !isDirective(directive) {
			out = append(out, directive)
			continue
		}
		if inInitBlock && closesLiteralBlock(directive) {
			out = append(out, "}", "#pragma SWIG_"+tag+"_INIT_END")
			inInitBlock = false
		}
		startsInitBlock := opensInitBlock(lines, i)
		end := directiveEnd(lines, i)
		directive = strings.Join(lines[i:end+1], "\n")
		i = end

		out = append(out, fmt.Sprintf("#pragma SWIG_%s_%d", tag, len(directives)))
		if opensBlock(directive) {
			out = append(out, "{")
		}
		if startsInitBlock {
			out = append(out, "{", "#pragma SWIG_"+tag+"_INIT_BEGIN")
			inInitBlock = true
		}
		directives = append(directives, directive)
	}

	return strings.Join(out, "\n"), directives
}

func restorePlaceholders(content, tag string, directives []string) string {
	content = regexp.MustCompile(`\n[ \t]*\{\n[ \t]*#pragma SWIG_`+tag+`_INIT_BEGIN`).ReplaceAllString(content, "")
	content = regexp.MustCompile(`\n?[ \t]*\}\n[ \t]*#pragma SWIG_`+tag+`_INIT_END`).ReplaceAllString(content, "")

	return placeholderRe.ReplaceAllStringFunc(content, func(match string) string {
		sub := placeholderRe.FindStringSubmatch(match)
		if sub[1] != tag {
			return match
		}
		idx, err := strconv.Atoi(sub[2])
		if err != nil || idx >= len(directives) {
			return match
		}
		directive := directives[idx]
		if opensBlock(directive) {
			// The directive already ends with its own "{": drop the dummy one.
			// Anything clang-format put after the dummy brace on the same line
			// stays, appended to the directive.
			return directive
		}
		// A "{" line following a placeholder we did not pad is real code
		// (e.g. Allman-style braces after a directive): keep it.
		return directive + sub[3]
	})
}

func formatFile(path string, check bool) (bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}

	hasCRLF := bytes.Contains(raw, []byte("\r\n"))
	content := strings.ReplaceAll(string(raw), "\r\n", "\n")

	tag := makeTag()
	guarded, directives := injectPlaceholders(content, tag)

	// Keep the directory: clang-format searches for .clang-format starting
	// from the assumed file's location, not from the working directory.
	assumed := strings.TrimSuffix(path, filepath.Ext(path)) + ".cpp"
	cmd := exec.Command("clang-format", "--assume-filename="+assumed, "-")
	cmd.Stdin = strings.NewReader(guarded)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			return false, fmt.Errorf("clang-format: %w", err)
		}
		return false, fmt.Errorf("clang-format: %s", msg)
	}

	result := restorePlaceholders(stdout.String(), tag, directives)
	if hasCRLF {
		result = strings.ReplaceAll(result, "\n", "\r\n")
	}

	out := []byte(result)
	if bytes.Equal(out, raw) {
		return false, nil
	}

	if !check {
		if err := os.WriteFile(path, out, info.Mode().Perm()); err != nil {
			return false, err
		}
	}

	return true, nil
}

func main() {
	check := false
	endOfOpts := false
	files := make([]string, 0, len(os.Args))

	for _, arg := range os.Args[1:] {
		if endOfOpts {
			files = append(files, arg)
			continue
		}
		switch arg {
		case "--":
			endOfOpts = true
		case "--check":
			check = true
		case "--version", "-v":
			fmt.Println(version)
			return
		case "--help", "-h":
			fmt.Println(usage)
			return
		default:
			if strings.HasPrefix(arg, "-") {
				fmt.Fprintf(os.Stderr, "clang-format-swig: unknown flag: %s\n", arg)
				os.Exit(2)
			}
			files = append(files, arg)
		}
	}

	if len(files) == 0 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}

	changed := false
	for _, f := range files {
		ok, err := formatFile(f, check)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %s: %v\n", f, err)
			os.Exit(1)
		}
		if ok {
			changed = true
			if check {
				fmt.Printf("would reformat %s\n", f)
			} else {
				fmt.Printf("reformatted %s\n", f)
			}
		}
	}

	if changed {
		os.Exit(1)
	}
}
