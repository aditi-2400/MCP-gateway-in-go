package jsonrpc

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
)

// Seeds cover each message kind and the edge cases the unit tests know
// about. The fuzzer mutates them; anything it finds that fails is saved in
// testdata/fuzz and runs with every `go test` from then on.
var messageSeeds = []string{
	`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"fs__read","arguments":{"path":"/tmp/x"}}}`,
	`{"jsonrpc":"2.0","id":"abc","method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`,
	`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`,
	`{"jsonrpc":"2.0","id":7,"result":{"content":[{"type":"text","text":"hi"}]}}`,
	`{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"bad","data":[1,2]}}`,
	`{"jsonrpc":"2.0","id":-9223372036854775808,"method":"x"}`,
	`{"jsonrpc":"2.0","id":9223372036854775808,"method":"x"}`,
	`{"jsonrpc":"2.0","id":1.5,"method":"x"}`,
	`{"jsonrpc":"2.0","id":1,"method":"x","params":[1]}`,
	`{"jsonrpc":"2.0","id":1,"method":"x","params":null}`,
	`{"jsonrpc":"2.0","id":1,"result":null}`,
	`{"jsonrpc":"2.0","id":1,"result":1,"error":{"code":1,"message":"x"}}`,
	`{"jsonrpc":"1.0","id":1,"method":"x"}`,
	`{"jsonrpc":"2.0","id":"\u0000\n","method":"x\ny","params":{"a":" "}}`,
	`[{"jsonrpc":"2.0","id":1,"method":"x"}]`,
	`  {"jsonrpc":"2.0" , "id" : 1 , "method" : "x" , "params" : { "a" : [ 1 , 2 ] } }  `,
	`{"jsonrpc":"2.0","jsonrpc":"2.0","id":1,"id":2,"method":"x"}`,
	`{`, ``, `null`, `"x"`, `1`,
}

func FuzzParse(f *testing.F) {
	for _, s := range messageSeeds {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		msg, err := Parse(data)

		// JSON allows whitespace around a value, so it must never change the
		// result. Without this, wrongly rejecting a valid message would pass.
		padded, paddedErr := Parse(append(append([]byte(" \t\r\n"), data...), " \r\n\t"...))
		if (err == nil) != (paddedErr == nil) || (err == nil && !sameMessage(msg, padded)) {
			t.Fatalf("whitespace around the input changed the result: %v vs %v (input %q)", err, paddedErr, data)
		}

		if err != nil {
			var rpcErr *Error
			if !errors.As(err, &rpcErr) || (rpcErr.Code != CodeParseError && rpcErr.Code != CodeInvalidRequest) {
				t.Fatalf("Parse error %v is not a parse or invalid-request *Error", err)
			}
			if msg != nil {
				t.Fatal("Parse returned a message and an error")
			}
			return
		}
		checkValid(t, msg)

		// The gateway forwards what it parsed, so encoding and parsing again
		// must give back the same message, and encode the same way.
		encoded, err := json.Marshal(msg)
		if err != nil {
			t.Fatalf("encode parsed message: %v", err)
		}
		if bytes.IndexByte(encoded, '\n') >= 0 {
			t.Fatalf("encoded message has a newline, which breaks stdio framing: %q", encoded)
		}
		again, err := Parse(encoded)
		if err != nil {
			t.Fatalf("re-parse of %q failed: %v (input %q)", encoded, err, data)
		}
		if !sameMessage(msg, again) {
			t.Fatalf("round trip changed the message:\n in  %q\n out %q", data, encoded)
		}
		reencoded, err := json.Marshal(again)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(encoded, reencoded) {
			t.Fatalf("encoding is not stable:\n %q\n %q", encoded, reencoded)
		}
	})
}

// checkValid checks the rules every parsed message must follow.
func checkValid(t *testing.T, msg *Message) {
	t.Helper()
	switch msg.Kind() {
	case KindRequest, KindNotification:
		if msg.Method == "" {
			t.Fatal("request or notification without a method")
		}
		if msg.Result != nil || msg.Error != nil {
			t.Fatal("request or notification with a result or error")
		}
		if msg.Params != nil && (len(msg.Params) == 0 || msg.Params[0] != '{') {
			t.Fatalf("params are not an object: %q", msg.Params)
		}
	case KindResponse:
		if (msg.Result != nil) == (msg.Error != nil) {
			t.Fatal("response without exactly one of result and error")
		}
		if msg.Result != nil && msg.ID == nil {
			t.Fatal("result response without an id")
		}
		if msg.Params != nil {
			t.Fatal("response with params")
		}
	default:
		t.Fatalf("unknown kind %v", msg.Kind())
	}
	for _, raw := range []json.RawMessage{msg.Params, msg.Result} {
		if raw != nil && !json.Valid(raw) {
			t.Fatalf("kept raw JSON is not valid: %q", raw)
		}
	}
}

// sameMessage compares two messages, treating raw JSON as equal when it
// says the same thing.
func sameMessage(a, b *Message) bool {
	if a.Method != b.Method || (a.ID == nil) != (b.ID == nil) || (a.ID != nil && *a.ID != *b.ID) {
		return false
	}
	if (a.Error == nil) != (b.Error == nil) {
		return false
	}
	if a.Error != nil && (a.Error.Code != b.Error.Code || a.Error.Message != b.Error.Message || !sameJSON(a.Error.Data, b.Error.Data)) {
		return false
	}
	return sameJSON(a.Params, b.Params) && sameJSON(a.Result, b.Result)
}

// Encoding raw JSON compacts it and escapes <, >, &, U+2028 and U+2029, so
// forwarded JSON means the same but may not be byte for byte the same.
// Putting both sides through the encoder compares what they mean.
func sameJSON(a, b json.RawMessage) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	ea, errA := json.Marshal(a)
	eb, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(ea, eb)
}

func FuzzID(f *testing.F) {
	for _, s := range []string{`1`, `-1`, `0`, `-0`, `"a"`, `""`, `"é\n"`, `1.0`, `1e3`, `null`, `true`, `{}`, `9223372036854775807`, `+1`, `01`} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		var id ID
		if err := id.UnmarshalJSON(data); err != nil {
			return
		}
		encoded, err := id.MarshalJSON()
		if err != nil {
			t.Fatalf("encode %v: %v", id, err)
		}
		if !json.Valid(encoded) {
			t.Fatalf("ID %q encodes to invalid JSON %q", data, encoded)
		}
		var again ID
		if err := again.UnmarshalJSON(encoded); err != nil {
			t.Fatalf("re-parse of %q: %v", encoded, err)
		}
		if again != id {
			t.Fatalf("ID %q round-tripped to %v, want %v", data, again, id)
		}
	})
}

// FuzzReader checks the stdio line reader against a plain reference: split
// on "\n", drop one trailing "\r", skip blank lines, refuse lines over the
// limit, and Parse the rest.
func FuzzReader(f *testing.F) {
	f.Add([]byte(messageSeeds[0]+"\n"+messageSeeds[2]+"\r\n\n"+messageSeeds[3]), 64)
	f.Add([]byte("\r\n\r\r\n"+messageSeeds[1]+"\n{\n"), 200)
	f.Add([]byte(`{"jsonrpc":"2.0","id":1,"result":"`+strings.Repeat("x", 5000)+`"}`+"\n"+messageSeeds[0]), 6000)
	f.Add([]byte(`{"jsonrpc":"2.0","id":1,"result":"`+strings.Repeat("x", 5000)+`"}`+"\n"+messageSeeds[0]), 100)
	f.Fuzz(func(t *testing.T, data []byte, maxSize int) {
		if maxSize < 1 || maxSize > 1<<16 {
			return
		}
		type outcome struct {
			msg *Message
			err error
		}
		var want []outcome
		for line := range bytes.SplitSeq(data, []byte("\n")) {
			line = bytes.TrimSuffix(line, []byte("\r"))
			switch {
			case len(line) == 0:
			case len(line) > maxSize:
				want = append(want, outcome{err: ErrMessageTooLarge})
			default:
				msg, err := Parse(line)
				want = append(want, outcome{msg, err})
			}
		}

		r := NewReader(bytes.NewReader(data), maxSize)
		for i := 0; ; i++ {
			msg, err := r.Read()
			if errors.Is(err, io.EOF) {
				if i != len(want) {
					t.Fatalf("reader stopped after %d results, reference has %d", i, len(want))
				}
				return
			}
			if i >= len(want) {
				t.Fatalf("reader gave result %d (%v, %v), reference has only %d", i, msg, err, len(want))
			}
			w := want[i]
			if (err == nil) != (w.err == nil) || (err != nil && err.Error() != w.err.Error()) {
				t.Fatalf("result %d: error %v, reference %v", i, err, w.err)
			}
			if err == nil && !sameMessage(msg, w.msg) {
				t.Fatalf("result %d: message differs from the reference", i)
			}
		}
	})
}
