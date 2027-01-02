package server

import (
	"bytes"
	"encoding/json"
	"math/rand"
	"strings"
	"testing"
)

func TestFastJSONValidMatchesStdlib(t *testing.T) {
	cases := []string{
		``,
		` `,
		`{}`,
		`[]`,
		`null`,
		`true`,
		`false`,
		`tru`,
		`truee`,
		`fals`,
		`nul`,
		`0`,
		`-0`,
		`01`,
		`-01`,
		`123`,
		`-123.456e+78`,
		`1e-0`,
		`1.`,
		`.1`,
		`-`,
		`1e`,
		`1e+`,
		`1e-`,
		`1.2.3`,
		`+1`,
		`""`,
		`"hello world 1234567890 abcdefgh"`,
		`"\"\\\/\b\f\n\r\t\u0020\uabcd\uABCD"`,
		`"\a"`,
		`"\u123"`,
		`"\u123g"`,
		`"unterminated`,
		`"raw\nline"`,
		"\"raw\nline\"",
		"\"raw\tline\"",
		"\"raw\x00line\"",
		"\"raw\x1fline\"",
		"\"中文测试 emoji 🚀 and ascii 12345678901234567890\"",
		"\"\x80\xff\xfe\"",
		`{"a":1,"b":[true,false,null,{"c":"hello \"world\""}]}`,
		`{"a":1,}`,
		`[1,2,]`,
		`{1:2}`,
		`{"a" 1}`,
		`{"a":}`,
		`{"a":1} trailing`,
		" \t\r\n{\"a\":1}\r\n ",
		"\v{\"a\":1}",
		"\f{\"a\":1}",
		strings.Repeat("[", 10000) + strings.Repeat("]", 10000),
		strings.Repeat("[", 10001) + strings.Repeat("]", 10001),
		strings.Repeat(`{"a":`, 10000) + `1` + strings.Repeat(`}`, 10000),
		strings.Repeat(`{"a":`, 10001) + `1` + strings.Repeat(`}`, 10001),
	}
	// Every single byte 0x00..0xFF inside a quoted string at every SWAR offset 0..15.
	for off := 0; off < 16; off++ {
		prefix := strings.Repeat("a", off)
		for b := 0; b < 256; b++ {
			s := `"` + prefix + string([]byte{byte(b)}) + `tail12345678"`
			cases = append(cases, s)
		}
	}
	for _, tc := range cases {
		raw := []byte(tc)
		want := json.Valid(raw)
		got := fastJSONValid(raw)
		if got != want {
			t.Fatalf("fastJSONValid(%q) = %v, stdlib json.Valid = %v", tc, got, want)
		}
	}
	rng := rand.New(rand.NewSource(42))
	alphabet := []byte(`{}[]:," \t\r\n0123456789-.eE+truefalsn\uabcdfxyz` + "\x00\x1f\x7f\x80\xff")
	for i := 0; i < 5000; i++ {
		n := rng.Intn(64)
		buf := make([]byte, n)
		for j := range buf {
			buf[j] = alphabet[rng.Intn(len(alphabet))]
		}
		if got, want := fastJSONValid(buf), json.Valid(buf); got != want {
			t.Fatalf("random %d fastJSONValid(%q) = %v, want %v", i, buf, got, want)
		}
	}
	big := []byte(`{"model":"m","messages":[{"role":"user","content":"` + strings.Repeat("hello world! ", 2000) + `"}]}`)
	if !fastJSONValid(big) {
		t.Fatal("valid big JSON rejected")
	}
	for i := 0; i < 500; i++ {
		mut := bytes.Clone(big)
		pos := rng.Intn(len(mut))
		mut[pos] = byte(rng.Intn(256))
		if got, want := fastJSONValid(mut), json.Valid(mut); got != want {
			t.Fatalf("mutated big at %d: fastJSONValid=%v, want %v", pos, got, want)
		}
	}
}
