package wake

import (
	"context"
	"time"

	"github.com/mateusz-klatt/iris/internal/binding"
	"github.com/mateusz-klatt/iris/internal/hook"
	"github.com/mateusz-klatt/iris/internal/hubclient"
)

type targetResolver interface {
	Primary() (binding.WakeTarget, bool)
	StartIfPrimary(binding.WakeTarget, func() error) (bool, error)
}

type nativeCommands interface {
	// check gives the failure detail, empty when the binary is usable, and whether the
	// failure is that the binary's version differs from the client's.
	check(context.Context, string) (binaryInfo, string, bool)
	// idle returns a queue admission and its status marker, or a fixed deferral reason.
	idle(context.Context, string) (bool, string)
	queue(context.Context, string, string, bool, func(func() error) (bool, error)) commandAnswer
}

type scanInitializer interface {
	initialScan(string) *hook.AntigravityScanCursor
}

type attentionRead struct {
	Attention hubclient.Attention
	Stream    string
	HighWater int64
}

type eventFrame struct {
	Stream string `json:"stream"`
	Cursor int64  `json:"cursor"`
	Kind   string `json:"kind"`
}

type eventConnection interface {
	Read(context.Context) (eventFrame, error)
	Close()
}

type wakeSource interface {
	WakeAllowed(context.Context, binding.WakeTarget) (bool, error)
	Attention(context.Context, binding.WakeTarget, int64, string) (attentionRead, error)
	Connect(context.Context, binding.WakeTarget, int64, string) (eventConnection, error)
}

type stepResult struct {
	Due       time.Time
	NotBefore time.Time
	FileWait  bool
}

// An engine belongs to one positive binding snapshot. The session's persistent
// ledger is shared across replacements; replacing an engine never clears it.
type engine struct {
	target        binding.WakeTarget
	resolver      targetResolver
	source        wakeSource
	store         *stateStore
	commands      nativeCommands
	clientVersion func() string
	now           func() time.Time
	observe       func(string)
	filePoll      time.Duration
	reason        hubclient.WakeReason
	hookSeen      bool
	cursor        int64
	stream        string
	// condition is the observation of a lasting condition the previous step ended in, or empty.
	condition string
}
