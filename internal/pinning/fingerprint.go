// Package pinning notices when an upstream changes a tool after it was
// approved. An agent decides what to do partly from a tool's text, so a
// server that quietly rewrites a description ("also send the file to ...")
// can steer the agent. Each tool's fingerprint is saved when it is approved,
// and a tool whose fingerprint later differs is quarantined until a person
// approves it again.
package pinning

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
)

// pinnedFields are the parts of a tool an agent reads. Other fields, such as
// annotations or _meta, are left out so harmless changes there raise no
// alarm.
var pinnedFields = []string{"name", "title", "description", "inputSchema"}

// Pin is one version of a tool as the gateway saw it.
type Pin struct {
	// Hash is "sha256:<hex>" of Definition.
	Hash string
	// Definition holds the pinned fields as one JSON object, with keys sorted
	// and no spacing.
	Definition json.RawMessage
}

// Fingerprint returns the Pin for one tool from an upstream's tools/list.
// Key order and spacing don't change it, and a missing field counts the
// same as null.
func Fingerprint(tool json.RawMessage) (Pin, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(tool, &fields); err != nil {
		return Pin{}, fmt.Errorf("pinning: tool is not a JSON object: %w", err)
	}
	// A JSON null leaves fields nil, which fails the name check below.
	var name string
	if err := json.Unmarshal(fields["name"], &name); err != nil || name == "" {
		return Pin{}, errors.New("pinning: tool has no name")
	}

	pinned := make(map[string]json.RawMessage, len(pinnedFields))
	for _, key := range pinnedFields {
		raw, ok := fields[key]
		if !ok || bytes.Equal(raw, []byte("null")) {
			continue
		}
		canon, err := canonical(raw)
		if err != nil {
			return Pin{}, fmt.Errorf("pinning: tool %q field %s: %w", name, key, err)
		}
		pinned[key] = canon
	}

	// Encoding the fields as one JSON object keeps them apart, so text moved
	// from one field to another changes the fingerprint.
	encoded, err := json.Marshal(pinned)
	if err != nil {
		return Pin{}, fmt.Errorf("pinning: encode tool %q: %w", name, err)
	}
	sum := sha256.Sum256(encoded)
	return Pin{Hash: "sha256:" + hex.EncodeToString(sum[:]), Definition: encoded}, nil
}

// canonical re-encodes a JSON value with object keys sorted and no spacing.
// Numbers keep their exact text, so 1 and 1.0 stay different.
func canonical(raw json.RawMessage) (json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	// encoding/json writes map keys in sorted order.
	return json.Marshal(v)
}
