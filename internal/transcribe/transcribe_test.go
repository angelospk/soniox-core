package transcribe

import (
	"testing"

	"github.com/angelospk/soniox-core/internal/soniox"
)

func TestOffsetSegmentTokens(t *testing.T) {
	original := soniox.TimedToken{Text: "hello", StartMs: 10, EndMs: 35, Speaker: "B", Language: "en", Confidence: .92}
	input := []soniox.TimedToken{original}
	got := offsetSegmentTokens(input, 1234, 3)
	want := original
	want.StartMs, want.EndMs, want.Segment = 1244, 1269, 3
	if len(got) != 1 || got[0] != want || input[0] != original {
		t.Fatalf("got %+v, input %+v", got, input)
	}
}
