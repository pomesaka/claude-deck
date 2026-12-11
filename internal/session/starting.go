package session

import "time"

// startingTimeout is how long a session may stay Starting before it is shown
// as waiting for the user.
// WHY 30 秒: 起動から最初の hook までは、手元では数秒で届く。届かないまま長引くのは、Claude Code が
// プロンプトより前に何かを聞いている（フォルダの信頼の確認など）か、起動が終わっていないとき。
// 信頼の確認の間に SessionStart の hook は届かない（2026-12-11、--no-workspace で初めて開いたフォルダで、
// Yes を押すまで store の session_chain が空だった。Claude Code の版は控えていない）。session.measure
// （rate-limits と context）が確認の間に届くかは未確認なので、それでは抜けさせない（heardFromProcess）。
// 秒数は pomesaka と決めた（2026-12-15）。
const startingTimeout = 30 * time.Second

// StartingStalledReason is the reason a stalled launch is shown with.
// WHY 「hook が届いていない」まで含める: deck-status のプラグインが読み込まれない起動（引数で
// プラグインや設定を外したとき、古い deckmod）では、起動を終えても hook が 1 つも届かず、ずっとこの
// 見え方になる。理由の文を信頼の確認だけに絞ると、その場合に誤った案内になる。
const StartingStalledReason = "起動時の確認（フォルダの信頼など）が出ているか、hook が届いていない。ウィンドウを開いて確かめる"

// shownStatus is the status a session in status, launched at launchedAt, is
// shown with at now: WaitingAction once it has been Starting for longer than
// startingTimeout, status otherwise. ViewStarting, Session.ShownStatus and the
// list's order all read it.
// A Starting session with no launch time is shown as it is: it cannot be said to have timed out.
func shownStatus(status Status, launchedAt *time.Time, now time.Time) Status {
	if status == StatusStarting && launchedAt != nil && now.Sub(*launchedAt) > startingTimeout {
		return StatusWaitingAction
	}
	return status
}

// ViewStarting returns s as it is shown at now: a launch that has heard
// nothing from its process for longer than startingTimeout is WaitingAction,
// with StartingStalledReason and WaitLaunch. Any other s is returned as is.
// WHY store に書かず読むときに導く: 時間切れを書くには時計で動く書き手が要り、TUI が動いていない間は
// 誰も書かない。読むときに導けば、list だけでも同じ答えになる。
// WHY wait_kind を付ける: 本物の waiting_action と見分ける手がかりが理由の文だけだと、list を読む側は
// 日本語の文の一致で判定することになり、文を直すと知らないうちに外れる（WaitKind の WHY と同じ）。
func ViewStarting(s Snapshot, now time.Time) Snapshot {
	shown := shownStatus(s.Status, s.LaunchedAt, now)
	if shown == s.Status {
		return s
	}
	s.Status = shown
	s.StatusReason = StartingStalledReason
	s.WaitKind = WaitLaunch
	return s
}
