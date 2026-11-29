package ai

import (
	"encoding/json"
	"testing"
)

// The stored encoding of a message must be a fixed point: decoding it and
// encoding it again gives the same bytes, whatever mix of Content and Parts
// the message was built with.
func TestMessageEncodingIsStableAcrossRoundTrip(t *testing.T) {
	image := ImagePart("png", []byte{0x89, 'P', 'N', 'G'})
	messages := map[string]Message{
		"content only":          {Role: "user", Content: "hi"},
		"single text part":      {Role: "tool", Parts: []ContentPart{{Type: "text", Text: "only"}}},
		"two text parts":        {Role: "user", Parts: []ContentPart{{Type: "text", Text: "a"}, {Type: "text", Text: "b"}}},
		"content and text part": {Role: "user", Content: "a", Parts: []ContentPart{{Type: "text", Text: "b"}}},
		"leading empty text":    {Role: "user", Parts: []ContentPart{{Type: "text"}, {Type: "text", Text: "b"}}},
		"text part with hints":  {Role: "user", Parts: []ContentPart{{Type: "text", Text: "a", MimeType: "text/plain"}, image}},
		"image then text":       {Role: "user", Parts: []ContentPart{image, {Type: "text", Text: "caption"}}},
		"content and image":     {Role: "user", Content: "look", Parts: []ContentPart{image}},
		"image only":            {Role: "tool", Parts: []ContentPart{image}},
		"empty":                 {Role: "assistant"},
		"hosted search": {Role: "assistant", Content: "answer", HostedSearch: []HostedSearch{
			{Type: "web_search", ID: "s1", Status: "completed", Queries: []string{"q"}, Sources: []SearchSource{{}}}}},
	}
	for name, message := range messages {
		t.Run(name, func(t *testing.T) {
			first, err := json.Marshal(message)
			if err != nil {
				t.Fatal(err)
			}
			var decoded Message
			if err := json.Unmarshal(first, &decoded); err != nil {
				t.Fatal(err)
			}
			second, err := json.Marshal(decoded)
			if err != nil {
				t.Fatal(err)
			}
			if string(first) != string(second) {
				t.Fatalf("encoding changed across a round trip:\n first: %s\nsecond: %s", first, second)
			}
			if got, want := decoded.TextContent(), message.TextContent(); got != want {
				t.Fatalf("text changed: %q, want %q", got, want)
			}
			if got, want := len(decoded.HostedSearch), len(message.HostedSearch); got != want {
				t.Fatalf("hosted searches read back = %d, want %d", got, want)
			}
		})
	}
}
