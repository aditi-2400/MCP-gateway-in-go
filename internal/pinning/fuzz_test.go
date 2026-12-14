package pinning

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"testing"
)

// Tool definitions come from upstream servers, which may be hostile, so the
// fingerprint code gets fuzzed like the JSON-RPC parser.
func FuzzFingerprint(f *testing.F) {
	for _, s := range []string{
		baseTool,
		`{"name":"x"}`,
		`{"name":"x","title":null,"description":"d","annotations":{"a":1}}`,
		`{"name":"x","inputSchema":{"b":1,"a":[1.0,1e2,-0," <&>"]}}`,
		`{"name":"x","name":"y","description":"dup keys"}`,
		`{"name":""}`, `{"name":7}`, `[]`, `null`, `{`, ``,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		pin, err := Fingerprint(json.RawMessage(data))
		if err != nil {
			return
		}
		sum := sha256.Sum256(pin.Definition)
		if pin.Hash != "sha256:"+hex.EncodeToString(sum[:]) {
			t.Fatalf("hash is not the SHA-256 of the definition")
		}

		// The stored definition only has pinned fields and is its own
		// standard form, so fingerprinting it again gives the same pin. The
		// CLI shows this text; a person can check the hash against it.
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(pin.Definition, &fields); err != nil {
			t.Fatalf("definition is not a JSON object: %v", err)
		}
		for key := range fields {
			if !slices.Contains(pinnedFields, key) {
				t.Fatalf("definition has unpinned field %q", key)
			}
		}
		again, err := Fingerprint(pin.Definition)
		if err != nil || again.Hash != pin.Hash || string(again.Definition) != string(pin.Definition) {
			t.Fatalf("fingerprint of the definition differs: %v %s vs %s", err, again.Hash, pin.Hash)
		}

		// Whitespace around the tool never changes the hash.
		padded, err := Fingerprint(json.RawMessage(" \n" + string(data) + "\t "))
		if err != nil || padded.Hash != pin.Hash {
			t.Fatalf("whitespace changed the fingerprint: %v", err)
		}
	})
}
