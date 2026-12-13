package mysql

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/fan/controlhub/internal/model"
)

func TestTruncateUTF8Runes_PreservesMultibyteValidity(t *testing.T) {
	// A 500-rune Chinese note is 1500 UTF-8 bytes (> 1000 bytes!). Previously,
	// byte-slicing [:1000] corrupted the UTF-8 sequence mid-rune. Rune-safe
	// truncation preserves all 555 runes intact.
	cnNote := strings.Repeat("核", 500)
	if len(cnNote) != 1500 || utf8.RuneCountInString(cnNote) != 500 {
		t.Fatalf("unexpected fixture byte/rune lengths: bytes=%d runes=%d", len(cnNote), utf8.RuneCountInString(cnNote))
	}
	summary := "Reconciled unknown execution SQLEXEC-000001 as failed: " + cnNote
	got := truncateUTF8Runes(summary, model.MaxChangeOutcomeSummaryRunes)
	if !utf8.ValidString(got) {
		t.Fatalf("truncated string is invalid UTF-8: %q", got)
	}
	if got != summary || utf8.RuneCountInString(got) != utf8.RuneCountInString(summary) {
		t.Fatalf("expected 555-rune (1555-byte) summary preserved intact, got runes=%d", utf8.RuneCountInString(got))
	}

	// Over-limit multi-byte UTF-8 string is capped cleanly at exact rune count without splitting any rune.
	overLimit := "Reconciled unknown execution SQLEXEC-000001 as failed: " + strings.Repeat("核", 1200)
	gotCapped := truncateUTF8Runes(overLimit, model.MaxChangeOutcomeSummaryRunes)
	if !utf8.ValidString(gotCapped) {
		t.Fatalf("over-limit truncated string is invalid UTF-8")
	}
	if utf8.RuneCountInString(gotCapped) != model.MaxChangeOutcomeSummaryRunes {
		t.Fatalf("rune count = %d, want %d", utf8.RuneCountInString(gotCapped), model.MaxChangeOutcomeSummaryRunes)
	}
	if !strings.HasPrefix(gotCapped, "Reconciled unknown execution SQLEXEC-000001 as failed: 核") {
		t.Fatalf("unexpected truncated prefix: %q", gotCapped[:64])
	}

	// Exact rune limit leaves string unchanged.
	if exact := truncateUTF8Runes(cnNote, 500); exact != cnNote {
		t.Fatalf("exact-length string should be unchanged")
	}
	// Mixed 4-byte emoji + CJK + ASCII never splits a rune.
	mixed := "状态✅" + strings.Repeat("🚀中", 300)
	gotMixed := truncateUTF8Runes(mixed, 500)
	if !utf8.ValidString(gotMixed) || utf8.RuneCountInString(gotMixed) != 500 {
		t.Fatalf("mixed UTF-8 truncation failed: valid=%v runes=%d", utf8.ValidString(gotMixed), utf8.RuneCountInString(gotMixed))
	}
	if empty := truncateUTF8Runes("abc", 0); empty != "" {
		t.Fatalf("maxRunes=0 should return empty string, got %q", empty)
	}
}
