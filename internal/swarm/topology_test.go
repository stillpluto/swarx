package swarm

import (
	"reflect"
	"strings"
	"testing"

	"github.com/stillpluto/swarx/internal/protocol"
)

func TestExpandTopologyCreatesOnlyRequestedRoutes(t *testing.T) {
	workers := []protocol.Worker{{Name: "alpha", ID: "a1"}, {Name: "beta", ID: "b1"}, {Name: "gamma", ID: "c1"}}
	a := []string{"a1"}
	b := []string{"b1"}
	c := []string{"c1"}
	lead := []string{protocol.MemberLead}
	group := []string{"a1", "b1", "c1"}
	for _, test := range []struct {
		name string
		req  protocol.ThreadRequest
		want []protocol.Thread
	}{
		{
			name: "omitted policy creates a pull-only custom route",
			req:  protocol.ThreadRequest{Name: " investigation ", Readers: []string{"beta"}, Writers: []string{"a1"}},
			want: []protocol.Thread{{Name: "investigation", Topology: "custom", Readers: b, Writers: a}},
		},
		{
			name: "star subscribers only follow their own spoke",
			req:  protocol.ThreadRequest{Topology: "star", Members: []string{"@alpha", "beta"}, Subscribers: []string{"b1"}},
			want: []protocol.Thread{
				{Name: "route/1", Readers: []string{"lead", "a1"}, Writers: []string{"lead", "a1"}},
				{Name: "route/2", Readers: []string{"lead", "b1"}, Writers: []string{"lead", "b1"}, Subscribers: b},
			},
		},
		{
			name: "pipeline grants only adjacent downstream reads",
			req:  protocol.ThreadRequest{Topology: "pipeline", Members: []string{"alpha", "b1", "gamma"}},
			want: []protocol.Thread{
				{Name: "route/1", Readers: b, Writers: a},
				{Name: "route/2", Readers: c, Writers: b},
			},
		},
		{
			name: "late fusion confines results to lead and keeps candidate writers",
			req:  protocol.ThreadRequest{Topology: "mesh", Mode: "late_fusion", Members: []string{"alpha", "beta", "gamma"}, Subscribers: []string{"lead"}},
			want: []protocol.Thread{{Name: "route", Mode: "late_fusion", Readers: lead, Writers: group, Subscribers: lead}},
		},
		{
			name: "barrier accepts the same workers listed in a different order",
			req:  protocol.ThreadRequest{Topology: "custom", Mode: "barrier", Share: "evidence", Readers: []string{"beta", "alpha"}, Writers: []string{"a1", "b1"}},
			want: []protocol.Thread{{Name: "route", Mode: "barrier", Share: "evidence", Readers: []string{"b1", "a1"}, Writers: []string{"a1", "b1"}}},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.req.Name == "" {
				test.req.Name = "route"
			}
			for i := range test.want {
				if test.want[i].Topology == "" {
					test.want[i].Topology = test.req.Topology
				}
				if test.want[i].Mode == "" {
					test.want[i].Mode = "immediate"
				}
				if test.want[i].Share == "" {
					test.want[i].Share = "full"
				}
			}
			got, err := expandTopology(test.req, workers)
			if err != nil || !reflect.DeepEqual(got, test.want) {
				t.Fatalf("expandTopology = %+v, %v; want %+v", got, err, test.want)
			}
		})
	}
}

func TestExpandTopologyRejectsInvalidGrants(t *testing.T) {
	workers := []protocol.Worker{{Name: "alpha", ID: "a1"}, {Name: "beta", ID: "b1"}, {Name: "gamma", ID: "c1"}}
	for _, test := range []struct {
		name    string
		req     protocol.ThreadRequest
		problem string
	}{
		{"retired topology cannot become a shared topic", protocol.ThreadRequest{Topology: "gossip", Members: []string{"alpha", "beta"}}, "unknown thread topology"},
		{"retired release mode cannot become immediate", protocol.ThreadRequest{Topology: "mesh", Members: []string{"alpha", "beta"}, Mode: "after_submit"}, "unknown thread mode"},
		{"custom cannot infer an audience", protocol.ThreadRequest{Writers: []string{"alpha"}}, "requires readers and writers"},
		{"ACL does not accept a blank member", protocol.ThreadRequest{Topology: "star", Members: []string{" "}}, "empty member"},
		{"past round ID stays unavailable", protocol.ThreadRequest{Topology: "star", Members: []string{"a0"}}, "current round"},
		{"ID and name cannot grant duplicate membership", protocol.ThreadRequest{Topology: "peer", Members: []string{"alpha", "a1"}}, "repeat member"},
		{"star cannot pair lead with itself", protocol.ThreadRequest{Topology: "star", Members: []string{"lead"}}, "omit lead"},
		{"pipeline subscription cannot make an upstream author a reader", protocol.ThreadRequest{Topology: "pipeline", Members: []string{"alpha", "beta"}, Subscribers: []string{"alpha"}}, "must have read access"},
		{"late fusion candidates cannot subscribe", protocol.ThreadRequest{Topology: "peer", Mode: "late_fusion", Members: []string{"alpha", "beta"}, Subscribers: []string{"beta"}}, "must have read access"},
		{"staged modes cannot mix readers and writers", protocol.ThreadRequest{Mode: "barrier", Readers: []string{"alpha", "beta"}, Writers: []string{"alpha", "gamma"}}, "same group"},
		{"one barrier cannot span multiple groups", protocol.ThreadRequest{Topology: "pipeline", Mode: "barrier", Members: []string{"alpha", "beta", "gamma"}}, "requires one thread"},
		{"lead cannot submit on a staged route", protocol.ThreadRequest{Topology: "peer", Mode: "barrier", Members: []string{"alpha", "lead"}}, "same group"},
		{"immediate mode cannot selectively disclose evidence", protocol.ThreadRequest{Topology: "peer", Share: "evidence", Members: []string{"alpha", "beta"}}, "share=evidence requires"},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.req.Name = "route"
			got, err := expandTopology(test.req, workers)
			if len(got) != 0 || !protocol.IsCode(err, protocol.ErrInvalidArgument) || !strings.Contains(err.Error(), test.problem) {
				t.Fatalf("expandTopology = %+v, %v; want invalid argument containing %q", got, err, test.problem)
			}
		})
	}
}
