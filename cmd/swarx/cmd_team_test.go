package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

func TestTeamFollowsOnlyServerSnapshot(t *testing.T) {
	md := startCLIMockDaemon(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		if r.Method != http.MethodGet || r.URL.RequestURI() != "/v2/tasks/t" {
			t.Errorf("unexpected read or mutation: %s %s", r.Method, r.URL)
		}
		testutil.WriteJSON(w, 200, protocol.TaskSnapshot{Task: protocol.Task{ID: "t", Round: 2}, NextAction: "Inspect pending report #9", Deliveries: []protocol.Delivery{{Seq: 9, Summary: "evidence"}}})
	})
	snap := runAppJSON[protocol.TaskSnapshot](t, md.sock, "--json", "team", "--task", "t")
	if snap.Task.Round != 2 || snap.NextAction != "Inspect pending report #9" || len(snap.Deliveries) != 1 || snap.Deliveries[0].Seq != 9 {
		t.Fatalf("incorrect snapshot: %+v", snap)
	}
	text := runAppOK(t, md.sock, "team", "--detach", "--task", "t")
	if !strings.Contains(text, snap.NextAction) || !strings.Contains(text, "evidence") || md.Count() != 2 {
		t.Fatalf("display: %s", text)
	}
}

func TestTeamIsolationAndVerifierOrder(t *testing.T) {
	t.Setenv("SWARX_TASK_ID", "")
	t.Setenv("SWARX_WORKER_ID", "")
	t.Setenv("SWARX_WORKER_TOKEN", "")
	for _, fix := range []bool{false, true} {
		var spawned []protocol.SpawnWorkerRequest
		md := startCLIMockDaemon(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			switch r.URL.Path {
			case protocol.PathProfiles:
				var req protocol.ListProfilesRequest
				if json.Unmarshal(body, &req) != nil || req.IncludeModels || req.LeadAgent != "pi" {
					t.Error("unexpected discovery")
				}
				testutil.WriteJSON(w, 200, protocol.ListProfilesResponse{Profiles: []protocol.ProfileView{{ID: "self", Source: "synthesized", Agent: "pi", Available: true}}, Candidates: []protocol.DetectedCLI{{Agent: "pi", Authorized: true}}})
			case protocol.PathTasks:
				var req protocol.CreateTaskRequest
				if json.Unmarshal(body, &req) != nil || req.Isolated == fix || req.WorktreeMode != protocol.WorktreeOff {
					t.Errorf("unexpected creation: %+v", req)
				}
				testutil.WriteJSON(w, 201, protocol.CreateTaskResponse{Task: protocol.Task{ID: "t", Isolated: req.Isolated}})
			case "/v2/tasks/t/workers":
				var req protocol.SpawnWorkerRequest
				if json.Unmarshal(body, &req) != nil {
					t.Error("invalid request")
				}
				spawned = append(spawned, req)
				testutil.WriteJSON(w, 201, protocol.SpawnWorkerResponse{Worker: protocol.Worker{ID: req.Name}, AssignmentPost: &protocol.BoardPost{Seq: int64(len(spawned)), Kind: protocol.PostAssignment}})
			default:
				t.Errorf("unexpected route %s", r.URL)
			}
		})
		args := []string{"--json", "team", "--agent", "pi", "--workspace", t.TempDir()}
		if fix {
			args = append(args, "--fix")
		}
		runAppOK(t, md.sock, append(args, "check")...)
		if len(spawned) != 2 {
			t.Fatalf("workers: %+v", spawned)
		}
		if fix {
			if spawned[0].Role != protocol.RoleVerifier || spawned[1].Role != protocol.RoleFixer || spawned[1].Verifier != spawned[0].Name {
				t.Fatalf("incorrect pairing: %+v", spawned)
			}
		} else if spawned[0].InitialAssignment != protocol.AssignmentReview || spawned[1].InitialAssignment != protocol.AssignmentReview {
			t.Fatalf("missing reviews: %+v", spawned)
		}
	}
}
