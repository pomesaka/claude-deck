# ドメイン用語集

claude-deck のコードと会話で使われる用語の定義。コードを読む前にここで概念を掴む。

> 用語の追加・変更時はこのファイルとコードを同時に更新すること。
> 対応する型がある場合は `パッケージ.型名` で示す。

## セッション

### Session

Claude Code との1つの対話セッション。claude-deck の中心概念。

Claude Code のプロセスライフサイクル、対話履歴、作業ディレクトリを追跡する。deck が割り振る ID（`session.DeckSessionID`、ランダムな hex）は Session の一生を通じて変わらない。1 つの Session は、`/clear` のたびに変わる複数のランタイムセッション ID を持つ（→ SessionChain）。

**型**: `session.Session`

### セッション名

deck が作成時に付ける名前（`emiri-f7d9` のような形）。作った後は変わらない。jj ワークスペースの名前とディレクトリ名、Claude Code の `--name`（SendMessage の宛先）を兼ねる。表示だけを変えたいときは Alias を使う。外部セッションでは、cwd のワークスペースのディレクトリ名か、ランタイムセッション ID の先頭 8 文字になる。

**フィールド**: `Session.Name`

### サブプロジェクト

リポジトリの中の、`project_markers`（`go.mod` など）のあるディレクトリ。`n` でサブプロジェクトを選ぶと、そのディレクトリで Claude Code を起動する。ワークスペース付きなら、ワークスペースの中の同じ相対パスで起動する。

**フィールド**: `Session.SubProjectDir`（リポジトリのルートからの相対パス。ルートなら空）

### Alias

利用者かセッション自身が `claude-deck alias` で付ける表示用の名前。TUI の一覧では、セッション名と並べて 2 行目の右に出る（preview ウィンドウのタイトルでは、セッション名の代わりに出る）。セッション名は jj ワークスペースの名前とディレクトリ名、Claude Code のセッション名（SendMessage の宛先）を兼ねていて変えられないので、表示だけを別に持つ。使えるのは英数字と `-` `_` `.` で、一意である必要はない。`close` などで操作するセッションの指定には使えない（`list --alias` で探せる）。

**フィールド**: `Session.Alias`

### ランタイムセッション ID

エージェントのランタイムが割り振る会話の ID。Claude Code では UUID、Codex ではスレッド ID。Claude Code では `/clear` と compact のたびに新しい ID になる。SessionChain の末尾が現在の ID。

**型**: `session.RuntimeSessionID`

### SessionChain

1つの Session が経験したランタイムセッション ID の履歴 (古い順)。`/clear` や compact のたびに末尾に新 ID が追加される。

**フィールド**: `Session.SessionChain []RuntimeSessionID`

### ForkedFrom

フォークで作った Session の分岐元のランタイムセッション ID。別の Session の SessionChain の要素を指す。フォークでなければ空。claude-deck の `f` か `claude-deck fork`（どちらも `ForkSession`）で作ったフォークにだけ付き、Claude Code の中で分岐させた会話は記録されない。`claude-deck tree` は、SessionChain と ForkedFrom からランタイムセッション ID の木を組み立てる。

**フィールド**: `Session.ForkedFrom RuntimeSessionID`

### セッションの起動引数（ClaudeArgs）

1 つのセッションにだけ足す Claude Code の起動引数。リポジトリの全セッションに付く project args（`config.toml` の `claude_args`）の写しで、効く範囲を 1 つのセッションにしたもの。起動、再開、restart のたびに、project args の後ろに足す。書くのは CLI の `new` と `fork`（`--` の後ろ）と `claude-deck args` で、store に残る。フォークは元のセッションの起動引数を引き継がない。

**フィールド**: `Session.ClaudeArgs`、`store.Record.ClaudeArgs`（列 `claude_args`）

### 送った文（Sent）

claude-deck が利用者の代わりにセッションへ打った文。`new` と `fork` の `--prompt`、`send`、`broadcast` で届けたときだけ記録する。Claude Code の会話の記録では、利用者が打った発言と同じ形（origin が human）になるので、この記録の SHA-256 と照らして見分ける。スラッシュコマンドは記録の上で別の形の行になるので記録しない。

**型**: `store.Sent`、`session.SentSource`（送り元）

## 状態モデル

### Origin

セッションのプロセスを誰が起動したか。

| 値 | 意味 |
|----|------|
| Deck | claude-deck が起動した。store に行がある（deck セッション） |
| External | JSONL から発見した、claude-deck の外で起動したセッション（外部セッション）。メモリだけに持ち、再開すると Deck として取り込む |

**型**: `session.Origin`

### Status

deck セッションの実行状態。動いている間の活動（Activity）か、終わり方。外部セッションかどうかは Status でなく Origin で表す。

| 値 | 意味 |
|----|------|
| Starting | claude-deck が Claude Code のプロセスを起動し（new、fork、再開、restart）、まだそのプロセスから何も届いていない。Codex の行は入らない（下の遷移の規則）。store に起動の時刻（`launched_at`）を持つ。起動から 30 秒を超えると、`list` と TUI は WaitingAction として見せる（下の「起動の長引き」） |
| Idle | プロセス起動済みだが Claude が処理中でない (Hook turn.complete) |
| Running | Claude が思考/実行中 (Hook turn.start / tool.call) |
| SubagentRunning | メインのターンは終わったが、バックグラウンドのサブエージェントが動いている (Hook turn.complete) |
| WaitingApproval | ツール承認待ち (Hook PermissionRequest) |
| WaitingAnswer | ユーザー質問待ち (Hook PermissionRequest / AskUserQuestion の tool.call) |
| WaitingAction | メインのターンを終えて、利用者が `!` のコマンドを実行するのを待っている。ターンの最後の返答の行頭に `! コマンド` があったとき (Hook classic.Stop と turn.complete)。理由（store の `status_reason`）と、何を待つかの種類（`wait_kind`。`! コマンド`は `command`、API の誤りで止まったときは `api_error`。長引いた起動は読むときに `launch` を付ける）を持ち、次のメインのターンの開始と `/clear` で外れる |
| Completed | プロセス終了 (ウィンドウのコマンドの `hook exited` / close / ウィンドウ消失の検知) |
| Error | 再開でワークスペースを作り直せなかった、または終了済みセッションの作業ディレクトリが消えている |
| Unknown | store にこの版の知らない値がある（新しい版の claude-deck が書いた）。動いているとも終わったとも扱わず、hook も再開も prune も行に触れない。外部セッションの Status もこれ |

Idle から WaitingAction までの 6 つが活動（**型**: `session.Activity`）で、hook と Codex の JSONL が報告できるのはこれだけ。Starting と活動が、動いている状態（`IsLive`）。

遷移の規則は次の 4 つ。

- Claude Code のプロセスを起動するたびに Starting にする（`beginLaunch`）。プロセスが状態を知らせる hook（status か session-start）が最初に届いたら抜ける。context と rate-limits（deckmod の Mod の `session.measure` から届く）では抜けない。信頼の確認の間に届くかを確かめておらず、届くなら確認が出たまま Idle に見えるためだ。Codex は hook が無く、起動を終えたと知らせる便りが無いので、起動した時点で Idle にする（`agentruntime.Provider.ReportsLaunch`）。抜けた先は status が知らせた活動で、session-start なら Idle（`leaveStarting`）。`claude_session_id` の有無では決めない。restart と再開では前の ID が最初から入っている
- hook が報告するステータス（Idle、Running、SubagentRunning、WaitingApproval、WaitingAnswer、WaitingAction）は、動いているセッションにだけ適用する。動いている間は、この 6 つのどれからどれへも移る。終了済み（Completed / Error）と Unknown の行には適用しない
- 終了は、ウィンドウのコマンドの `hook exited`、`x` と `claude-deck close`、ウィンドウ消失の検知の 3 経路で記録し、Completed にする。すでに Error の行は Error のまま
- Completed と Error から抜けるのは、再開（`r`）で Starting に、TUI の起動時にそのセッションの tmux ウィンドウが生きていた場合に Idle に、の 2 つだけ。ウィンドウが生きていた場合はプロセスを起動していないので Starting にしない。外部セッションを再開すると、deck のセッションとして取り込んでから再開する

**起動の長引き**: 起動から 30 秒を超えても Starting のままの行は、store を書き換えず、読むとき（`session.ViewStarting`、`Session.Snapshot` が通す）に WaitingAction と理由「起動時の確認（フォルダの信頼など）が出ているか、hook が届いていない」で見せる。deck-status のプラグインが読み込まれない起動も、hook が届かないのでこう見える。TUI が動いていなくても `list` で同じに見え、`send`、`broadcast`、`restart` もこの見え方で判定する（入力欄が画面に見つからなければ断る）。本物の WaitingAction と理由の文で見分けずに済むよう、`wait_kind` に `launch` を付ける。起動の時刻の無い Starting の行は Starting のまま見せる

**型**: `session.Status`

## インフラ

### トランスクリプト（JSONL）

Claude Code が `~/.claude/projects/<project>/<uuid>.jsonl` に書き出すセッションログ。対話のプロンプト、レスポンス、ツール実行を含む。claude-deck の一次データソース。

**関連**: `internal/usage/`

### Store

JSONL が「Claude Code の記録」なのに対し、Store（`{DataDir}/deck.db`）は「deck の記録」で、deck セッションの信頼できる唯一の情報源。外部セッション（Origin が External）は持たない。

### Workspace

jj (Jujutsu) のワークスペース機能で作成される隔離作業ディレクトリ。各セッションが独立したファイルシステム状態を持てる。名前はセッション名と同じで、`{DataDir}/workspace/` の下に作る。

**関連**: `internal/jj/`

### Isolation

deck セッションがどこでプロセスを動かすか。直接起動（リポジトリかサブプロジェクトのディレクトリで、ワークスペースなし）か、そのセッションの Workspace の中か。作った後は変わらない。ワークスペース付きのセッションは、close でワークスペースを消した後もワークスペース付きのままで、再開すると作り直す。外部セッションを取り込むと、cwd が jj ワークスペースでも直接起動になる。いつ作り、いつ消すかは [data-lifecycle.md](data-lifecycle.md#隔離isolation)。

**型**: `session.Isolation`
