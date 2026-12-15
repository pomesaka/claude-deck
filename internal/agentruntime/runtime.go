// Package agentruntime describes the external coding-agent CLI that backs a
// deck session.
package agentruntime

// Provider identifies the backing agent runtime implementation.
type Provider string

const (
	ProviderClaude Provider = "claude"
	ProviderCodex  Provider = "codex"
)

// ReportsLaunch reports whether the runtime tells the deck that a launch is
// over: Claude Code does, through the deck-status plugin's hooks.
// WHY Codex は false: Codex には hook が無い。会話の記録（rollout）が最初の入力の前に作られるか、
// resume の起動で書かれるかは確かめていない（2026-12-12、手元の codex は本体のバイナリが無く動かせなかった）。
// 便りの届かない起動を Starting にすると、入力を待っていても 30 秒後に起動の長引きに見える。
func (p Provider) ReportsLaunch() bool {
	return p == ProviderClaude
}

// LaunchMode describes how the runtime process should start.
type LaunchMode int

const (
	LaunchNew LaunchMode = iota
	LaunchResume
	LaunchFork
)

// StartRequest is a runtime-neutral process start description.
// Runtime implementations translate it to concrete CLI command/args.
type StartRequest struct {
	Mode LaunchMode

	// SessionID is the runtime conversation/thread ID used by resume/fork.
	SessionID string
	Prompt    string
	WorkDir   string

	SessionName    string
	PermissionMode string
	// PluginDir is a Claude Code plugin directory to load for this process.
	// Runtimes without a plugin mechanism ignore it.
	PluginDir      string
	AdditionalArgs []string
}

// StartSpec contains the concrete process command and arguments for a runtime.
type StartSpec struct {
	Command string
	Args    []string
}

// Runtime translates deck lifecycle operations into runtime-specific CLI
// commands and arguments.
// WHY NOT Manager で provider を分岐する: 起動引数・transcript・状態の取り方が provider ごとに違い、
// provider を足すたびにセッションのライフサイクルの中心が膨らむ。provider を選ぶのは
// buildManagerConfig（cmd/claude-deck/main.go）と usage.formatFor だけにする。例外は、hook の有無で
// 分かれる Manager.adoptRuntimeID。
type Runtime interface {
	Provider() Provider
	StartSpec(StartRequest) StartSpec
}
