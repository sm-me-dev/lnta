package agent

import "testing"

func TestSummaryExtractorStreamsAcrossArbitraryChunks(t *testing.T) {
	raw := `{"outcome":"completed","verification_inputs":{"summary":"nested"},"summary":"Top apps\n- \"quoted\" \u263A \ud83d\ude00","target_artifacts":"x"}`
	want := "Top apps\n- \"quoted\" ☺ 😀"

	for chunkSize := 1; chunkSize <= len(raw); chunkSize++ {
		ext := newSummaryExtractor()
		var got string
		for i := 0; i < len(raw); i += chunkSize {
			end := i + chunkSize
			if end > len(raw) {
				end = len(raw)
			}
			got += ext.Feed(raw[i:end])
		}
		if got != want {
			t.Fatalf("chunk size %d: summary = %q, want %q", chunkSize, got, want)
		}
	}
}

func TestSummaryExtractorHandlesSplitEscapesAndUTF8(t *testing.T) {
	ext := newSummaryExtractor()
	var got string
	for _, chunk := range []string{
		`{"summary":"caf`,
		"\xc3",
		"\xa9 \\u0041 \\uD83D",
		`\uDE00 \n end"}`,
	} {
		got += ext.Feed(chunk)
	}
	if want := "café A 😀 \n end"; got != want {
		t.Fatalf("summary = %q, want %q", got, want)
	}
}

func TestSummaryExtractorIgnoresFieldsAfterSummary(t *testing.T) {
	ext := newSummaryExtractor()
	got := ext.Feed(`{"summary":"answer","nested":{"summary":"ignored"}}`)
	if got != "answer" {
		t.Fatalf("summary = %q", got)
	}
}
