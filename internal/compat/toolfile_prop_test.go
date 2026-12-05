package compat

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// TestProp_JSONEncodedToolOutputFilesBecomeText: a tool output that is a
// JSON-encoded content array holding an input_file part is read as content
// parts, so a text file arrives as its text and its base64 payload never
// reaches the model, while a JSON result with no image or file stays
// verbatim (64101b5; C10 in docs/property-tests.md).
func TestProp_JSONEncodedToolOutputFilesBecomeText(t *testing.T) {
	word := rapid.StringMatching(`[A-Za-z]{3,10}`)
	rapid.Check(t, func(t *rapid.T) {
		fileText := "FILE " + strings.Join(rapid.SliceOfN(word, 1, 30).Draw(t, "file"), " ")
		b64 := base64.StdEncoding.EncodeToString([]byte(fileText))
		var parts []any
		var texts []string
		n := rapid.IntRange(0, 3).Draw(t, "texts")
		at := rapid.IntRange(0, n).Draw(t, "fileAt")
		for i := 0; i <= n; i++ {
			if i == at {
				parts = append(parts, map[string]any{"type": "input_file", "filename": "notes.txt", "file_data": "data:text/plain;base64," + b64})
			}
			if i < n {
				tx := "TEXT " + word.Draw(t, "text")
				texts = append(texts, tx)
				parts = append(parts, map[string]any{"type": "input_text", "text": tx})
			}
		}
		var v any = parts
		if len(parts) == 1 && rapid.Bool().Draw(t, "single") {
			v = parts[0]
		}
		raw, _ := json.Marshal(v)
		got, images := splitToolOutput(string(raw))
		if len(images) != 0 {
			t.Fatalf("text file produced images %v", images)
		}
		if strings.Contains(got, b64) {
			t.Fatalf("base64 payload passed through: %q", got)
		}
		if !strings.Contains(got, fileText) {
			t.Fatalf("file text %q missing from %q", fileText, got)
		}
		for _, tx := range texts {
			if !strings.Contains(got, tx) {
				t.Fatalf("text part %q missing from %q", tx, got)
			}
		}
		// an ordinary JSON result is kept as it is
		plain, _ := json.Marshal(map[string]any{"result": texts, "file": "notes.txt"})
		if got, _ := splitToolOutput(string(plain)); got != string(plain) {
			t.Fatalf("plain JSON result %s rewritten to %q", plain, got)
		}
	})
}
