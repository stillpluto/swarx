package protocol

import "time"

// ThreadRequest controls one round. The daemon derives the actor from the
// connection. Member is an optional subscription target for the lead only.
type ThreadRequest struct {
	Action      string   `json:"action,omitempty" mcp:"Defaults to list. Isolate before spawning to restrict the unthreaded board in this round. Create named routes after spawning." enum:"list,isolate,create,invite,close,subscribe,unsubscribe,advance,audit" mcpWorker:"List your threads or manage your own notifications." workerEnum:"list,subscribe,unsubscribe"`
	Name        string   `json:"name,omitempty" mcp:"Thread name or prefix for create. Optional filter for list and audit."`
	Topology    string   `json:"topology,omitempty" mcp:"Use readers/writers for custom (default) or members for star, peer, mesh and pipeline. Subscriptions work with any topology." enum:"custom,star,peer,mesh,pipeline" mcpWorker:""`
	Members     []string `json:"members,omitempty" mcp:"Current worker names/IDs. Pipeline follows this order. Peer fixes two participants. An immediate mesh allows future invites." mcpWorker:""`
	Readers     []string `json:"readers,omitempty" mcp:"Who may read future posts. Does not subscribe them." mcpWorker:""`
	Writers     []string `json:"writers,omitempty" mcp:"Who may publish." mcpWorker:""`
	Subscribers []string `json:"subscribers,omitempty" mcp:"Initial subscribers among readers. Omit for pull-only." mcpWorker:""`
	Mode        string   `json:"mode,omitempty" mcp:"Immediate by default. Barrier freezes one post per writer and releases copies when all submit. Late fusion keeps submissions private to each author and lead." enum:"immediate,barrier,late_fusion" mcpWorker:""`
	Share       string   `json:"share,omitempty" mcp:"Fields released by a barrier. Evidence releases only the dedicated evidence text." enum:"full,evidence" mcpWorker:""`
	Member      string   `json:"member,omitempty" mcp:"Subscription target. Omit for the lead." mcpWorker:""`
	Events      []string `json:"events,omitempty" mcp:"Subscribe to selected content types, e.g. evidence or artifact. Omit for every type."`
	Reason      string   `json:"reason,omitempty" mcp:"Required to advance an incomplete barrier. Optional closing summary." mcpWorker:""`
}

// Thread stores instance IDs, never reusable display names. Each published
// post snapshots its audience; inviting a reader cannot reveal old material.
type Thread struct {
	Name        string              `json:"name"`
	Topology    string              `json:"topology"`
	Mode        string              `json:"mode"`
	Share       string              `json:"share"`
	Readers     []string            `json:"readers"`
	Writers     []string            `json:"writers"`
	Subscribers []string            `json:"subscribers,omitempty"`
	Events      map[string][]string `json:"events,omitempty"`
	Since       map[string]int64    `json:"since,omitempty"`
	Frozen      map[string]int64    `json:"frozen,omitempty"`
	Closed      bool                `json:"closed,omitempty"`
	Missing     []string            `json:"missing,omitempty"`
	Reason      string              `json:"reason,omitempty"`
}

type ThreadResponse struct {
	Viewer   string           `json:"viewer"`
	Round    int              `json:"round"`
	Isolated bool             `json:"isolated"`
	Threads  []Thread         `json:"threads"`
	Posts    []BoardPost      `json:"posts,omitempty"`
	Audit    []ThreadActivity `json:"audit,omitempty"`
}

// ThreadActivity records observable actions, not whether an agent understood
// or accepted the message.
type ThreadActivity struct {
	SourceSeq int64     `json:"source_seq,omitempty"`
	Round     int       `json:"round"`
	Seq       int64     `json:"seq,omitempty"`
	Thread    string    `json:"thread,omitempty"`
	Member    string    `json:"member"`
	Action    string    `json:"action"`
	At        time.Time `json:"at"`
}

type MessageInfo struct {
	Round     int     `json:"round,omitempty"`
	Thread    string  `json:"thread,omitempty"`
	Content   string  `json:"content,omitempty"`
	Evidence  string  `json:"evidence,omitempty"`
	Cites     []int64 `json:"cites,omitempty"`
	SourceSeq int64   `json:"source_seq,omitempty"`
	Frozen    bool    `json:"frozen,omitempty"`
}
