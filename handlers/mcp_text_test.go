package handlers

import (
	"strings"
	"testing"
)

func TestMCPTextTurnsHTMLIntoPlainText(t *testing.T) {
	for in, want := range map[string]string{
		"<p>Hello<br>there</p><p>Second</p>":         "Hello\nthere\nSecond",
		"<ul><li>One</li><li>Two</li></ul>":          "- One\n- Two",
		"<p>Fish &amp; chips &lt;b&gt;</p>":          "Fish & chips <b>",
		"Plain &amp; text stays as typed":            "Plain &amp; text stays as typed",
		"Line   \n\n\n\n\nNext":                      "Line\n\nNext",
		"<script>x</script><strong>Bold</strong> ok": "xBold ok",
	} {
		if got := mcpText(in); got != want {
			t.Errorf("mcpText(%q) = %q, want %q", in, got, want)
		}
	}
	long := mcpText(strings.Repeat("a", 20001))
	if !strings.HasSuffix(long, " [truncated]") || len([]rune(long)) != 20000+len(" [truncated]") {
		t.Errorf("long body kept %d runes", len([]rune(long)))
	}
}

func TestMCPLimitCutsOnRunes(t *testing.T) {
	if got := mcpLimit("héllo wörld", 5); got != "héllo..." {
		t.Errorf("got %q", got)
	}
	if got := mcpLimit("short", 10); got != "short" {
		t.Errorf("got %q", got)
	}
}
