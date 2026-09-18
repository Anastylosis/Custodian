package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// The binary exactly as Stash drives it: one JSON-RPC request on stdin, one
// answer on stdout, and stdin closing to end the session.
func TestRun_AnswersOverStdio(t *testing.T) {
	in := strings.NewReader(`{"method":"RPCRunner.Run","params":[{"server_connection":{},"args":{"op":"version"}}],"id":0}` + "\n")
	var out, errOut bytes.Buffer

	if code := run(in, &out, &errOut); code != 0 {
		t.Fatalf("exit code %d, stderr %q", code, errOut.String())
	}

	var reply struct {
		ID     int `json:"id"`
		Result struct {
			Error  *string `json:"error"`
			Output struct {
				OK       bool   `json:"ok"`
				Version  string `json:"version"`
				Protocol int    `json:"protocol"`
			} `json:"output"`
		} `json:"result"`
		Error any `json:"error"`
	}
	if err := json.Unmarshal(out.Bytes(), &reply); err != nil {
		t.Fatalf("stdout is not one JSON-RPC reply: %v\n%s", err, out.String())
	}
	if reply.Error != nil || reply.Result.Error != nil {
		t.Fatalf("reply carries an error: %s", out.String())
	}
	if !reply.Result.Output.OK || reply.Result.Output.Version == "" || reply.Result.Output.Protocol == 0 {
		t.Errorf("reply = %s", out.String())
	}
	// stdout is the RPC channel: a stray log line there corrupts the session.
	if n := bytes.Count(bytes.TrimSpace(out.Bytes()), []byte("\n")); n != 0 {
		t.Errorf("stdout carries more than the reply: %q", out.String())
	}
}

// A refusal is an answer, not a crash: exit 0, ok=false, and a line in
// Stash's log.
func TestRun_RefusalIsAnAnswer(t *testing.T) {
	in := strings.NewReader(`{"method":"RPCRunner.Run","params":[{"server_connection":{},"args":{"op":"remove","path":"relative/clip.en.srt"}}],"id":0}` + "\n")
	var out, errOut bytes.Buffer
	if code := run(in, &out, &errOut); code != 0 {
		t.Fatalf("exit code %d", code)
	}
	if !strings.Contains(out.String(), `"code":"forbidden"`) {
		t.Errorf("stdout = %s", out.String())
	}
	if !strings.Contains(errOut.String(), "\x01w\x02custodian-fs: refused remove") {
		t.Errorf("stderr = %q", errOut.String())
	}
}
