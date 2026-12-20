package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Fails the test if clang-format is not on PATH.
func requireClangFormat(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("clang-format"); err != nil {
		t.Fatalf("clang-format not on PATH: %v", err)
	}
}

// writeClangFormatConfig drops a minimal, deterministic .clang-format into dir
// so test output does not vary with the user's installed clang-format defaults.
func writeClangFormatConfig(t *testing.T, dir string) {
	t.Helper()
	cfg := strings.Join([]string{
		"BasedOnStyle: LLVM",
		"IndentWidth: 4",
		"ColumnLimit: 100",
		"",
	}, "\n")
	if err := os.WriteFile(filepath.Join(dir, ".clang-format"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestInjectPlaceholders(t *testing.T) {
	in := strings.Join([]string{
		"%module mylib",
		"",
		"%{",
		"#include \"mylib.h\"",
		"%}",
		"",
		"    %include \"typemaps.i\"", // indented directive must be matched
		"int x;",
	}, "\n")

	out, directives := injectPlaceholders(in, "TAG01")
	if len(directives) != 4 {
		t.Fatalf("expected 4 directives, got %d: %v", len(directives), directives)
	}
	for _, want := range []string{
		"#pragma SWIG_TAG01_0",
		"#pragma SWIG_TAG01_1",
		"#pragma SWIG_TAG01_2",
		"#pragma SWIG_TAG01_3",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q\n%s", want, out)
		}
	}
	if strings.Contains(out, "%module") || strings.Contains(out, "%include") {
		t.Errorf("output still contains raw %% directives:\n%s", out)
	}
	if !strings.Contains(out, "#include \"mylib.h\"") {
		t.Errorf("non-directive line was modified:\n%s", out)
	}
}

func TestRestorePlaceholdersRoundTrip(t *testing.T) {
	in := strings.Join([]string{
		"%module mylib",
		"%{",
		"#include \"mylib.h\"",
		"%}",
		"    %include \"typemaps.i\"",
		"int x;",
	}, "\n")

	guarded, directives := injectPlaceholders(in, "ABC123")
	got := restorePlaceholders(guarded, "ABC123", directives)
	if got != in {
		t.Errorf("round-trip mismatch\nwant:\n%s\ngot:\n%s", in, got)
	}
}

func TestOpensBlock(t *testing.T) {
	for directive, want := range map[string]bool{
		"%typemap(in) int {":           true,
		"%extend Foo {  ":              true,
		"    %typemap(out) int {":      true,
		"%{":                           false,
		"%inline %{":                   false,
		"%typemap(in) int %{":          false,
		"%typemap(in) int { $1 = 0; }": false,
		"%typemap(in) int":             false,
		"%module mylib":                false,
	} {
		if got := opensBlock(directive); got != want {
			t.Errorf("opensBlock(%q) = %v, want %v", directive, got, want)
		}
	}
}

func TestContinuesDirective(t *testing.T) {
	for line, want := range map[string]bool{
		"%typemap(python,freearg) Foo *INPUT,":        true,
		"                         Foo *INPUT_NULLOK,": true,
		"\t\t\tFoo *INPUT,  ":                         true,
		"%typemap(in) Foo *, // comment":              true,
		"                         Foo *INPUT_NULLOK":  false,
		"%typemap(in) int {":                          false,
		"%module mylib":                               false,
		// A comma inside a trailing comment does not continue the directive.
		"%module mylib // A comment, with commas,": false,
		// An open parenthesis is handled by closingParenLine instead.
		"%name(Foo) int MyFoo(": false,
	} {
		if got := continuesDirective(line); got != want {
			t.Errorf("continuesDirective(%q) = %v, want %v", line, got, want)
		}
	}
}

func TestDirectiveEnd(t *testing.T) {
	for _, tc := range []struct {
		name string
		src  string
		want int
	}{
		{"single line", "%module mylib\nint x;", 0},
		{"balanced", "%name(Foo) int MyFoo(int a);\nint x;", 0},
		{"comma", "%typemap(in) Foo *,\n  Bar *\n{", 1},
		{"open parenthesis", "%name(Foo) int MyFoo(\n  int a, // First\n\n  int b\n);\nint x;", 4},
		{"comma then closing line", "%name(Foo) int MyFoo(int a,\n  int b\n);\nint x;", 2},
		{"nested", "%name(Foo) int MyFoo(\n  int (*cb)(int),\n  int b = (1)\n);\nint x;", 3},
		{"comma after closing", "%typemap(in) (\n  int a\n),\n  Foo *\n{", 3},
		{"line comment", "%native(Foo) Foo; // Done manually :-(\nint x;\nint f(int a);", 0},
		{"block comment", "%name(Foo) int MyFoo(\n  int a /* 1)\n 2) */\n);\nint x;", 3},
		{"literals", "%name(Foo) int MyFoo(\n  char a = ')',\n  char *b = \"\\\")\"\n);\nint x;", 3},
		// Never closed: do not swallow what follows.
		{"unclosed before directive", "%name(Foo) int MyFoo(\nint x;\n%{\n)", 0},
		{"unclosed at end of file", "%name(Foo) int MyFoo(\nint x;", 0},
		// Literal %text blocks.
		{"text block", "%text %{\nhello\n%}\nint x;", 2},
		{"text block indented closer", "  %text %{\n  hello\n  %} // end\nint x;", 2},
		{"text block opener with content", "%text %{ hello\nworld\n%}\nint x;", 2},
		{"text block single line", "%text %{ hello %}\nint x;\n%{\n%}", 0},
		{"text block unclosed", "%text %{\nhello\nint x;", 0},
		{"text block unclosed with comma", "%text %{ hello,\nint x;", 0},
		{"text block unclosed with paren", "%text %{ hello (\nworld\n);", 0},
		{"text block inline close before later block", "%text %{\nhello %}\nint x;\n%{\n%}", 0},
		{"text prefix other directive", "%text_extra %{\nhello\n%}", 0},
	} {
		if got := directiveEnd(strings.Split(tc.src, "\n"), 0); got != tc.want {
			t.Errorf("%s: directiveEnd = %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestInjectPlaceholdersMultiLineDirective(t *testing.T) {
	in := strings.Join([]string{
		"%typemap(python,freearg) Foo *INPUT,",
		"                         Foo *INPUT_NULLOK",
		"{",
		"if ($source) $source->Release();",
		"}",
		"%typemap(in) Bar *,",
		"             Baz * {",
		"$1 = 0;",
		"}",
	}, "\n")

	out, directives := injectPlaceholders(in, "ABC123")
	want := strings.Join([]string{
		"#pragma SWIG_ABC123_0",
		"{",
		"if ($source) $source->Release();",
		"}",
		"#pragma SWIG_ABC123_1",
		"{",
		"$1 = 0;",
		"}",
	}, "\n")
	if out != want {
		t.Errorf("unexpected placeholders\nwant:\n%s\ngot:\n%s", want, out)
	}
	wantDirectives := []string{
		"%typemap(python,freearg) Foo *INPUT,\n                         Foo *INPUT_NULLOK",
		"%typemap(in) Bar *,\n             Baz * {",
	}
	if strings.Join(directives, "|") != strings.Join(wantDirectives, "|") {
		t.Errorf("unexpected directives\nwant: %q\ngot:  %q", wantDirectives, directives)
	}

	if got := restorePlaceholders(out, "ABC123", directives); got != in {
		t.Errorf("round-trip mismatch\nwant:\n%s\ngot:\n%s", in, got)
	}
}

func TestInjectPlaceholdersAddsDummyBrace(t *testing.T) {
	in := strings.Join([]string{
		"%typemap(in) int {",
		"$1 = 0;",
		"}",
		"%inline %{",
		"int x;",
		"%}",
	}, "\n")

	out, _ := injectPlaceholders(in, "TAG01")
	want := strings.Join([]string{
		"#pragma SWIG_TAG01_0",
		"{",
		"$1 = 0;",
		"}",
		"#pragma SWIG_TAG01_1",
		"int x;",
		"#pragma SWIG_TAG01_2",
	}, "\n")
	if out != want {
		t.Errorf("unexpected placeholders\nwant:\n%s\ngot:\n%s", want, out)
	}
}

func TestRestorePlaceholdersRoundTripWithBlocks(t *testing.T) {
	in := strings.Join([]string{
		"%typemap(in) int {",
		"$1 = 0;",
		"}",
		// Allman-style brace on its own line is real code, not our dummy.
		"%typemap(out) int",
		"{",
		"$result = 0;",
		"}",
	}, "\n")

	guarded, directives := injectPlaceholders(in, "ABC123")
	got := restorePlaceholders(guarded, "ABC123", directives)
	if got != in {
		t.Errorf("round-trip mismatch\nwant:\n%s\ngot:\n%s", in, got)
	}
}

func TestInitBlockRoundTrip(t *testing.T) {
	in := strings.Join([]string{
		"%init %{",
		// Braces of the body itself are real code, not our dummies.
		"{",
		"foo();",
		"}",
		"%}",
		"%init %{",
		"%}",
		"%{",
		"int x;",
		"%}",
	}, "\n")

	guarded, directives := injectPlaceholders(in, "ABC123")
	want := strings.Join([]string{
		"#pragma SWIG_ABC123_0",
		"{",
		"#pragma SWIG_ABC123_INIT_BEGIN",
		"{",
		"foo();",
		"}",
		"}",
		"#pragma SWIG_ABC123_INIT_END",
		"#pragma SWIG_ABC123_1",
		"#pragma SWIG_ABC123_2",
		"{",
		"#pragma SWIG_ABC123_INIT_BEGIN",
		"}",
		"#pragma SWIG_ABC123_INIT_END",
		"#pragma SWIG_ABC123_3",
		"#pragma SWIG_ABC123_4",
		"int x;",
		"#pragma SWIG_ABC123_5",
	}, "\n")
	if guarded != want {
		t.Errorf("unexpected placeholders\nwant:\n%s\ngot:\n%s", want, guarded)
	}
	if got := restorePlaceholders(guarded, "ABC123", directives); got != in {
		t.Errorf("round-trip mismatch\nwant:\n%s\ngot:\n%s", in, got)
	}
}

func TestInitBlockWithoutClosingLineIsNotPadded(t *testing.T) {
	// A dummy "{" without its "}" would indent the rest of the file.
	for _, in := range []string{
		"%init %{\nfoo();",
		"%init %{\nfoo(); %}\nint x;\n%{\n%}",
	} {
		guarded, directives := injectPlaceholders(in, "ABC123")
		if strings.Contains(guarded, "INIT_BEGIN") || strings.Contains(guarded, "INIT_END") {
			t.Errorf("unclosed block was padded:\n%s", guarded)
		}
		if got := restorePlaceholders(guarded, "ABC123", directives); got != in {
			t.Errorf("round-trip mismatch\nwant:\n%s\ngot:\n%s", in, got)
		}
	}
}

func TestTextBlockRoundTrip(t *testing.T) {
	textBlock := strings.Join([]string{
		"%text %{",
		"Print each item from the Tcl list:",
		"",
		"     foreach item $items { puts $item }",
		"%include \"not_a_separate_directive.i\"",
		"%}",
	}, "\n")
	in := strings.Join([]string{
		"int  before(int a,int b);",
		textBlock,
		"%{",
		"int  after(int c,int d);",
		"%}",
	}, "\n")

	guarded, directives := injectPlaceholders(in, "ABC123")
	want := strings.Join([]string{
		"int  before(int a,int b);",
		"#pragma SWIG_ABC123_0",
		"#pragma SWIG_ABC123_1",
		"int  after(int c,int d);",
		"#pragma SWIG_ABC123_2",
	}, "\n")
	if guarded != want {
		t.Errorf("unexpected placeholders\nwant:\n%s\ngot:\n%s", want, guarded)
	}
	if len(directives) != 3 || directives[0] != textBlock {
		t.Errorf("unexpected directives: %q", directives)
	}
	if got := restorePlaceholders(guarded, "ABC123", directives); got != in {
		t.Errorf("round-trip mismatch\nwant:\n%s\ngot:\n%s", in, got)
	}
}

func TestRestoreKeepsCodeAfterDummyBrace(t *testing.T) {
	// A style that keeps short blocks on one line may put the body right after
	// the dummy brace: it must follow the restored directive.
	got := restorePlaceholders(
		"#pragma SWIG_ABC123_0\n  { $1 = 0; }",
		"ABC123",
		[]string{"%typemap(in) int {"},
	)
	if want := "%typemap(in) int { $1 = 0; }"; got != want {
		t.Errorf("want %q, got %q", want, got)
	}
}

func TestRestoreOnlyMatchesOurTag(t *testing.T) {
	// A pragma with a different tag must be left alone.
	const foreign = "#pragma SWIG_FFFFFF_0"
	guarded, directives := injectPlaceholders("int x;\n%module mylib", "ABC123")
	withForeign := guarded + "\n" + foreign
	got := restorePlaceholders(withForeign, "ABC123", directives)
	if !strings.Contains(got, foreign) {
		t.Errorf("foreign pragma was incorrectly replaced:\n%s", got)
	}
}

func TestRestoreOutOfRangeIndexIsLeftAlone(t *testing.T) {
	// Simulate clang-format somehow producing a bogus higher index.
	const bogus = "#pragma SWIG_ABC123_999"
	got := restorePlaceholders(bogus, "ABC123", []string{"%module mylib"})
	if got != bogus {
		t.Errorf("expected bogus index to be preserved, got: %q", got)
	}
}

func TestFormatFileChangesAndIsIdempotent(t *testing.T) {
	requireClangFormat(t)
	dir := t.TempDir()
	writeClangFormatConfig(t, dir)

	src := strings.Join([]string{
		"%module   mylib",
		"",
		"%{",
		"#include \"mylib.h\"",
		"%}",
		"",
		"int  add(int   a,int b);",
		"",
		"%inline %{",
		"int multiply(int a,int b){return a*b;}",
		"%}",
		"",
	}, "\n")
	path := filepath.Join(dir, "sample.i")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	changed, err := formatFile(path, false)
	if err != nil {
		t.Fatalf("first format failed: %v", err)
	}
	if !changed {
		t.Fatal("expected first run to report a change")
	}

	formatted, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	body := string(formatted)

	// SWIG directives must be preserved verbatim.
	for _, want := range []string{"%module   mylib", "%{", "%}", "%inline %{"} {
		if !strings.Contains(body, want) {
			t.Errorf("SWIG directive %q was lost:\n%s", want, body)
		}
	}

	// No placeholder pragma should leak into the output.
	if strings.Contains(body, "#pragma SWIG_") {
		t.Errorf("placeholder leaked into output:\n%s", body)
	}

	// Second run is a no-op.
	changed2, err := formatFile(path, false)
	if err != nil {
		t.Fatalf("second format failed: %v", err)
	}
	if changed2 {
		t.Errorf("expected idempotent second run; output:\n%s", body)
	}
}

func TestFormatFileIndentsDirectiveBlocks(t *testing.T) {
	requireClangFormat(t)
	dir := t.TempDir()
	writeClangFormatConfig(t, dir)

	src := strings.Join([]string{
		"%module mylib",
		"%typemap(in) int {",
		"$1 = PyLong_AsLong($input);",
		"if (PyErr_Occurred()) {",
		"return NULL;",
		"}",
		"}",
		"%extend Foo {",
		"int bar() { return 1; }",
		"}",
		"%typemap(out) int",
		"{",
		"$result = PyLong_FromLong($1);",
		"}",
		"",
	}, "\n")
	want := strings.Join([]string{
		"%module mylib",
		"%typemap(in) int {",
		"    $1 = PyLong_AsLong($input);",
		"    if (PyErr_Occurred()) {",
		"        return NULL;",
		"    }",
		"}",
		"%extend Foo {",
		"    int bar() { return 1; }",
		"}",
		"%typemap(out) int",
		"{",
		"    $result = PyLong_FromLong($1);",
		"}",
		"",
	}, "\n")
	path := filepath.Join(dir, "sample.i")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := formatFile(path, false); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(path)
	if string(got) != want {
		t.Errorf("unexpected output\nwant:\n%s\ngot:\n%s", want, got)
	}
}

func TestFormatFileIndentsInitBlock(t *testing.T) {
	requireClangFormat(t)

	src := strings.Join([]string{
		"%{",
		"static int x;",
		"%}",
		"%init %{",
		"// Comment",
		"PyDict_SetItemString(d, \"error\", PyWinExc_ApiError);",
		"if (PyType_Ready(&FooType) == -1) {",
		"return NULL;",
		"}",
		"%}",
		"%init %{",
		"foo();",
		"%}",
		"%init %{",
		"%}",
		"// After",
		"int y;",
		"",
	}, "\n")
	want := strings.Join([]string{
		"%{",
		"static int x;",
		"%}",
		"%init %{",
		"    // Comment",
		"    PyDict_SetItemString(d, \"error\", PyWinExc_ApiError);",
		"    if (PyType_Ready(&FooType) == -1) {",
		"        return NULL;",
		"    }",
		"%}",
		"%init %{",
		"    foo();",
		"%}",
		"%init %{",
		"%}",
		"// After",
		"int y;",
		"",
	}, "\n")

	for name, extra := range map[string]string{
		"default": "",
		// These styles move braces around or join short blocks on one line.
		"short blocks": "AllowShortBlocksOnASingleLine: Always\n",
		"Allman":       "BreakBeforeBraces: Allman\n",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			cfg := "BasedOnStyle: LLVM\nIndentWidth: 4\nColumnLimit: 100\n" + extra
			if err := os.WriteFile(filepath.Join(dir, ".clang-format"), []byte(cfg), 0o644); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "sample.i")
			if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
				t.Fatal(err)
			}

			want := want
			if name == "Allman" {
				want = strings.ReplaceAll(want, " == -1) {", " == -1)\n    {")
			}
			if _, err := formatFile(path, false); err != nil {
				t.Fatal(err)
			}
			got, _ := os.ReadFile(path)
			if string(got) != want {
				t.Errorf("unexpected output\nwant:\n%s\ngot:\n%s", want, got)
			}

			changed, err := formatFile(path, false)
			if err != nil {
				t.Fatal(err)
			}
			if changed {
				t.Error("expected idempotent second run")
			}
		})
	}
}

func TestFormatFileMultiLineDirective(t *testing.T) {
	requireClangFormat(t)
	dir := t.TempDir()
	writeClangFormatConfig(t, dir)

	// Continuation lines of a multi-line directive used to reach clang-format
	// as C code. It then parsed the block before them as a braced list and
	// collapsed it onto the directive line, one more block on every run.
	src := strings.Join([]string{
		"%typemap(python,argout) Foo **OUTPUT {",
		"MAKE_OUTPUT_INTERFACE($source, $target, IID_Foo)",
		"}",
		"%typemap(python,argout) Bar **OUTPUT {",
		"MAKE_OUTPUT_INTERFACE($source, $target, IID_Bar)",
		"}",
		"",
		"%typemap(python,freearg) Foo *INPUT,",
		"                         Foo *INPUT_NULLOK,",
		"\t\t\t Bar *INPUT",
		"{",
		"if ($source) $source->Release();",
		"}",
		"",
	}, "\n")
	want := strings.Join([]string{
		"%typemap(python,argout) Foo **OUTPUT {",
		"    MAKE_OUTPUT_INTERFACE($source, $target, IID_Foo)",
		"}",
		"%typemap(python,argout) Bar **OUTPUT {",
		"    MAKE_OUTPUT_INTERFACE($source, $target, IID_Bar)",
		"}",
		"",
		// The directive, continuation lines included, is preserved verbatim.
		"%typemap(python,freearg) Foo *INPUT,",
		"                         Foo *INPUT_NULLOK,",
		"\t\t\t Bar *INPUT",
		"{",
		"    if ($source)",
		"        $source->Release();",
		"}",
		"",
	}, "\n")
	path := filepath.Join(dir, "sample.i")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := formatFile(path, false); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(path)
	if string(got) != want {
		t.Errorf("unexpected output\nwant:\n%s\ngot:\n%s", want, got)
	}

	changed, err := formatFile(path, false)
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		got, _ = os.ReadFile(path)
		t.Errorf("expected idempotent second run; output:\n%s", got)
	}
}

func TestFormatFileOpenParenthesisDirective(t *testing.T) {
	requireClangFormat(t)
	dir := t.TempDir()
	writeClangFormatConfig(t, dir)

	// The parameters of such a declaration used to reach clang-format without
	// the line opening the parenthesis. It left them as is, and applied their
	// indentation to the rest of the file.
	declaration := strings.Join([]string{
		"%name (ReportEvent) PyObject *MyReportEvent (",
		"     HANDLE     hEventLog,\t// @pyparm <o PyHANDLE>|EventLog||Handle (to an event log",
		"     WORD       wType\t\t// @pyparm int|Type||win32con.EVENTLOG_* value",
		"    );",
	}, "\n")
	src := declaration + "\n\n%{\nint  foo() {\nreturn 1;\n}\n%}\n// Comment\nint  x;\n"
	// The declaration is preserved verbatim.
	want := declaration + "\n\n%{\nint foo() { return 1; }\n%}\n// Comment\nint x;\n"
	path := filepath.Join(dir, "sample.i")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := formatFile(path, false); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(path)
	if string(got) != want {
		t.Errorf("unexpected output\nwant:\n%s\ngot:\n%s", want, got)
	}

	changed, err := formatFile(path, false)
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Error("expected idempotent second run")
	}
}

func TestFormatFilePreservesTextBlock(t *testing.T) {
	requireClangFormat(t)
	dir := t.TempDir()
	writeClangFormatConfig(t, dir)

	textBlock := strings.Join([]string{
		"%text %{",
		"Print each item from the Tcl list:",
		"",
		"    set index 0",
		"    foreach item $items {",
		"        puts [format {%d: %s} $index $item]",
		"        incr index",
		"    }",
		"%}",
	}, "\n")
	src := "int  before(int   a,int b){return a+b;}\n\n" +
		textBlock +
		"\n\nint  after(int   c,int d){return c*d;}\n"
	want := "int before(int a, int b) { return a + b; }\n\n" +
		textBlock +
		"\n\nint after(int c, int d) { return c * d; }\n"
	path := filepath.Join(dir, "sample.i")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	changed, err := formatFile(path, false)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("expected first run to report a change")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("unexpected output\nwant:\n%s\ngot:\n%s", want, got)
	}

	changed, err = formatFile(path, false)
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Error("expected idempotent second run")
	}
}

func TestFormatFileCheckModeDoesNotWrite(t *testing.T) {
	requireClangFormat(t)
	dir := t.TempDir()
	writeClangFormatConfig(t, dir)

	src := "%module mylib\nint  x;\n"
	path := filepath.Join(dir, "sample.i")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	changed, err := formatFile(path, true)
	if err != nil {
		t.Fatalf("check failed: %v", err)
	}
	if !changed {
		t.Fatal("expected --check to report changed=true")
	}
	got, _ := os.ReadFile(path)
	if string(got) != src {
		t.Errorf("--check must not modify the file; got:\n%s", got)
	}
}

func TestFormatFilePreservesCRLF(t *testing.T) {
	requireClangFormat(t)
	dir := t.TempDir()
	writeClangFormatConfig(t, dir)

	src := "%module mylib\r\nint  x;\r\n"
	path := filepath.Join(dir, "sample.i")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := formatFile(path, false); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(path)
	if !bytes.Contains(got, []byte("\r\n")) {
		t.Errorf("CRLF line endings were not preserved: %q", got)
	}
	if bytes.Contains(bytes.ReplaceAll(got, []byte("\r\n"), []byte{}), []byte("\n")) {
		t.Errorf("output mixes CRLF and LF: %q", got)
	}
}

func TestFormatFilePreservesPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permissions test")
	}
	requireClangFormat(t)
	dir := t.TempDir()
	writeClangFormatConfig(t, dir)

	src := "%module mylib\nint  x;\n"
	path := filepath.Join(dir, "sample.i")
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := formatFile(path, false); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Errorf("permissions not preserved: want 0600, got %o", got)
	}
}
