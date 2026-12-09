package server

import "testing"

func TestParseMistralWorkerOutputSkipsProgressLines(t *testing.T) {
	stdout := "[browser] binary=/usr/bin/chrome version=157\n[A] registered identity=x\n{\"ok\":false,\"status\":\"failed\",\"error\":\"RuntimeError: no verification code\"}\n"
	out, err := parseMistralWorkerOutput([]byte(stdout))
	if err != nil || out.OK || out.Error != "RuntimeError: no verification code" {
		t.Fatalf("out = %+v err = %v", out, err)
	}
	if _, err := parseMistralWorkerOutput([]byte("[browser] only progress\n")); err == nil {
		t.Fatal("progress-only output must not parse as a result")
	}
}
