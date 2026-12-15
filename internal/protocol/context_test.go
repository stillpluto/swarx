package protocol

import (
	"encoding/json"
	"testing"
)

func TestSearchContextRequestModes(t *testing.T) {
	for _, raw := range []string{
		`{"query":"中段"}`,
		`{"query":"中段","skip":0}`,
		`{"id":"obs_fixture"}`,
		`{"id":"obs_fixture","offset":0}`,
		`{"recent":1}`,
		`{"recent":5,"skip":3}`,
	} {
		var request SearchContextRequest
		if err := json.Unmarshal([]byte(raw), &request); err != nil {
			t.Errorf("unmarshal %s: %v", raw, err)
		}
	}
	for _, raw := range []string{
		`{}`,
		`{"skip":1}`,
		`{"query":"match","offset":0}`,
		`{"query":"match","skip":-1}`,
		`{"query":"match","task_id":"other"}`,
		`{"id":"obs_fixture","offset":-1}`,
		`{"id":"obs_fixture","skip":0}`,
		`{"id":"obs_fixture","query":"match"}`,
		`{"recent":0}`,
		`{"recent":6}`,
		`{"recent":1,"offset":0}`,
		`{"recent":1,"query":"match"}`,
		`{"recent":1,"id":"obs_fixture"}`,
		`{"recent":1,"round":2}`,
		`{"recent":1,"worker_id":"other"}`,
	} {
		var request SearchContextRequest
		if err := json.Unmarshal([]byte(raw), &request); !IsCode(err, ErrInvalidArgument) {
			t.Errorf("unmarshal %s = %v, want invalid argument", raw, err)
		}
	}
}
