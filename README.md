# Taskmaster

設定ファイルに書かれたプログラムを子プロセスとして起動し、生かし続ける監視デーモン
（supervisord 相当）。フォアグラウンドに留まり、制御シェルから状態を見たり start / stop したりできる。
動きの理由と、それを書いたコードの場所は[仕組みの要点](#仕組みの要点)にある。

> [!NOTE]
> **現状は起動・再起動・停止、イベントログ、制御シェル、設定の再読み込みまで実装済み。** 設定を読み、`autostart` の program を起動して STARTING → RUNNING → EXITED の遷移を追い、
> `autorestart` / `exitcodes` で上げ直す。`starttime` 内に死んだ起動失敗は BACKOFF を挟んで再試行し、`startretries` を超えると FATAL。
> SIGINT / SIGTERM を受けると全 program を `stopsignal` → `stoptime` 経過で SIGKILL の順に止めてから終了する（どちらもプロセスグループ宛）。
> 遷移・起動・SIGKILL・受けたシグナルは[イベントログ](#イベントログ)のファイルに 1 行ずつ追記する。`umask` は子にだけ効く。
> 制御シェルでは `status` / `start` / `stop` / `restart` / `reload` / `quit` / `logs` / `describe` / `top` が使える。
> SIGHUP かシェルの `reload` で設定ファイルを読み直し、program ごとの差分だけを反映する。変わっていない program のプロセスは再起動しない。

## ビルドと実行

```sh
make build                                  # _output/bin/taskmasterd
./_output/bin/taskmasterd -c <config.yaml>  # 起動し、SIGINT / SIGTERM で全プロセスを止めるまで前面で待つ（何が起きたかは taskmasterd.log に出る）
```

| フラグ | 意味 |
|---|---|
| `-c <path>` | 設定ファイル（既定 `taskmasterd.yaml`） |
| `-l <path>` | イベントログのファイル（既定 `taskmasterd.log`、カレントディレクトリ）。追記で開き、開けなければ子を 1 つも起動せずに終了する |
| `-u <ユーザー名>` | root で起動したとき、子を起動する前に taskmasterd 自身をこのユーザーに変える。子も同じユーザーで動く。環境変数は変えないので、子の `HOME` や `USER` は taskmasterd を起動したときの値のまま。変えたい program には `env` で渡す。root でなければ何もしない。イベントログと、起動時の設定にある出力ファイルは変わる前に開き、reload は変わったあとのユーザーで行う |
| `-noshell` | 制御シェルを出さない。SIGINT / SIGTERM を受けるまで監視を続ける |
| `-syslog-level <値>` | イベントログのうち、選んだレベル以上の行を、同じ機械の syslog にも送る。値は `error` / `warn` / `info`。付けなければ送らない（[syslog への送信](#syslog-への送信)） |
| `-V` | バージョンを表示して終了 |

制御シェルは stdin を読み、読み切ったら Ctrl-D と同じく `quit` で終了する。
そのため、`< /dev/null`、`nohup`、スクリプトの中の `&` のように stdin が空のまま起動すると、子を起動した直後に全部止めて終わる。
端末を持たずに監視を続けるときは `-noshell` を付ける。

```sh
./_output/bin/taskmasterd -noshell -c <config.yaml> < /dev/null &   # 止めるときは kill -TERM <pid>
printf 'status\nquit\n' | ./_output/bin/taskmasterd -c <config.yaml>  # パイプでコマンドを流すと、読み切った時点で終わる
```

制御シェルで打った行は `$HOME/.taskmaster_history` に 1 行ずつ追記する。taskmasterd を起動し直しても、前回までに打った行を上下キーで出せる。
空の行と、直前と同じ行は書かない。起動したときにファイルが 500 行を超えていれば、新しいほうの 500 行に切り詰める。
`$HOME` が取れないとき、またはファイルを開けないとき（`-u` で変わったあとのユーザーが `$HOME` に書けない場合など）は、その回に打った行だけを上下キーで出せる。

`make test` でテスト（`-race`）、`make vet` で `go vet`。

動作確認用の設定は `configs/` にある。

- `configs/taskmasterd.yaml` — `scripts/test.sh` を被験プロセスにした 11 program と、フルバッファの python（`fullbuf`）。`${TM_ROOT}` を使うので、
  `mise` を通さないときは `TM_ROOT=$PWD ./_output/bin/taskmasterd -c configs/taskmasterd.yaml`
- `configs/minimal.yaml` — `${TM_ROOT}/logs/` に書く最小例。`TM_ROOT` の渡し方は `configs/taskmasterd.yaml` と同じ

`python3 scripts/check-defense.py` は、ディフェンスで試される操作（子の kill、起動しないプロセス、大量の出力、変な入力、起動し直したあとの上キーの履歴、Ctrl-D / `quit` / SIGTERM での終了）を、
`configs/taskmasterd.yaml` で起動した taskmasterd に擬似端末越しに打って確かめる。先に `make build` が要る。約 1 分半かかる。

`make e2e` は、taskmasterd を子プロセスとして起動し、`status` の出力とイベントログで次を確かめる（`test/e2e.py`、約 1 分）。
`configs/taskmasterd.yaml` の 12 program が全部起動すること、reload で変えていない program の pid が変わらないこと、program の追加と削除、`numprocs` だけの増減、`cmd` の変更で止めてから起動し直すこと、壊れた設定を読ませても今の設定のまま動き続けること。
`noisy` の出力が 1 時間・1 日でどれだけディスクを使うかの試算も出す。`make e2e E2E_ARGS='resize cmd'` でシナリオを選べる。

## 仕組みの要点

動きの理由と、それを書いたコードの場所。各項目の 1 文目が答えで、続きがその根拠。図と詳しい説明は [wiki の全体像](https://github.com/GawinGowin/Taskmaster/wiki/Overview)にある。

| 知りたいこと | コードの場所 |
|---|---|
| イベントを処理するループ | [`controller.go`](internal/controller/controller.go) の `run` |
| 子の起動と、終了を待つ goroutine | [`controller.go`](internal/controller/controller.go) の `start`、[`process.go`](internal/process/process.go) の `Start` / `buildCmd` |
| 子が終了したあとの分岐 | [`controller.go`](internal/controller/controller.go) の `run` の `case evExited` |
| 起動の失敗と再試行 | [`controller.go`](internal/controller/controller.go) の `startFailed` |
| 停止シグナルと SIGKILL | [`controller.go`](internal/controller/controller.go) の `stop` / `sendSignal`、`run` の `case evStopTimeout` |
| taskmasterd の終了 | [`controller.go`](internal/controller/controller.go) の `beginShutdown` / `isAllTerminal` |
| 設定の差分と反映 | [`spec.go`](internal/config/spec.go) の `Diff`、[`controller.go`](internal/controller/controller.go) の `reload` |
| 子の出力の読み書き | [`pump.go`](internal/process/pump.go) の `pump`、[`sink.go`](internal/process/sink.go) の `Sink` |
| 制御シェルと補完 | [`shell.go`](internal/controller/shell.go) の `Run` / `request`、[`completer.go`](internal/controller/completer.go) の `Do` |

### taskmasterd がすること

設定ファイルに書いた program を子プロセスとして起動し、終了を検知して、設定の条件に合えば起動し直す。
フォアグラウンドに留まり、同じ端末の制御シェルから `status` / `start` / `stop` / `restart` / `reload` で操作する。
直接使う外部ライブラリは、行編集の `chzyer/readline` と設定を読む `yaml.v3` の 2 つ。`golang.org/x/sys` は readline が使う間接の依存で、子の管理は標準ライブラリだけで書いている。

### 状態を書き換えるのはイベントループ 1 本だけ

プロセスの状態を mutex で守らないのは、書き換える goroutine がイベントループ（`run`）の 1 本しかないから。
子の終了を待つ goroutine、タイマー、シグナルを受ける goroutine、制御シェルは、起きたことをイベントとして channel に送るだけで、状態には触らない。

- シェルの要求には返信用の channel が付いていて、ループがそこに応答を返す。シェルが `Readline()` で入力を待っている間も、ループは別の goroutine なので止まらない
- `start` の応答は `STARTING` に移した直後に返る。`RUNNING` になるまで待つと、その間ほかのイベントを処理できない
- 古いタイマーが新しいプロセスを止めることはない。起動のたびに世代番号（`gen`）を 1 進め、イベントの `gen` が今の値と違えば捨てる
- ループが持つデータのうち、外の goroutine が直接読むのは補完に使う program 名の一覧だけで、`atomic.Pointer` で一覧ごと差し替える。`Sink` と `View` の mutex は出力を守るもので、状態とは関係ない

### 子の終了は `cmd.Wait()` で知る

子ごとに goroutine を 1 本起動して `cmd.Wait()` で待ち、戻ったら `evExited` をループに送る。`cmd.Wait()` が終了状態を回収するので、ゾンビも残らない。

SIGCHLD（子が終了したときに、カーネルが親に送るシグナル）は使わない。
続けて届いた SIGCHLD は 1 つにまとまることがあり、Go の `signal.Notify` ではどの子が終了したかも分からない。そのため、SIGCHLD で終了を知るなら、受けるたびに終了した子を全部探す処理（`wait4(-1)` の繰り返しなど）が要る。
この処理が `cmd.Wait()` より先に終了状態を取ると、`cmd.Wait()` は `no child processes` で失敗し、終了コードが分からなくなる。

### 子が終了したあとの処理は、終了したときの状態で決まる

`case evExited` に来た時点で、子はもう終了している。SIGKILL を送るのはここではなく `case evStopTimeout`。

| 終了したときの状態 | 処理 |
|---|---|
| `STARTING` | 起動から `starttime` 秒たつ前なら、起動の失敗として `startFailed` を呼ぶ。`BACKOFF` に移し、失敗の回数 × 500 ms 待って起動し直す。回数が `startretries` を超えたら `FATAL`。`starttime` 秒以上たっていれば、`RUNNING` に移してから `RUNNING` の行の処理をする |
| `RUNNING` | `EXITED` に移し、`autorestart` に従って起動し直す。taskmasterd の終了中は起動し直さない |
| `STOPPING` | `STOPPED` に移す。reload で設定から消えたか、`numprocs` を減らして余ったプロセスなら、管理の対象から外す。`restart` などの予約（`StartAfterStop`）があれば、失敗の回数を 0 に戻して起動する |

### 起動の失敗と、稼働後の終了は `starttime` で分ける

起動から `starttime` 秒たつ前に終了したら起動の失敗で、`startretries` の対象になる。たったあとの終了は `autorestart` の対象になる。

- 起動の失敗では、終了コードが `exitcodes` にあっても見ない
- `startretries: 2` なら、最初の 1 回と再試行の 2 回で、合計 3 回起動する
- `RUNNING` になると失敗の回数は 0 に戻る。`crashloop` が何度終了しても `FATAL` にならないのはこのため

実行ファイルが無くて子を起動できないとき（下の表の 1・2 行目）は、`starttime` の値によらず起動の失敗として扱い、再試行のあと `FATAL` になる。
`/` を含むパスに `umask` を付けた program（3 行目）は、[umask を設定する踏み台](#umask--子にだけ効かせる)までは起動できていて、踏み台が exec に失敗して終了コード 127 で終わる。
この終了も `starttime` で分けるので、起動の失敗になるのは起動から `starttime` 秒たつ前に終わったときだけになる。
`starttime: 0` では稼働後の終了になり、`autorestart` が `always` か、`unexpected` で `exitcodes` に 127 が無ければ、待ち時間なしで起動し直し続けて `FATAL` にならない。

`FATAL` になったときの `status` の `INFO` は、`cmd` の書き方と `umask` の有無で変わる。

| `cmd` の書き方 | `umask` | `INFO` |
|---|---|---|
| `nosuchcmd`（`PATH` から探す） | あってもなくても同じ | `exec: "nosuchcmd": executable file not found in $PATH` |
| `/no/such/file`（`/` を含む） | なし | `fork/exec /no/such/file: no such file or directory` |
| `/no/such/file`（`/` を含む） | あり | `exit status 127` |

### シグナルで終了した子は、常に予期しない終了として扱う

`autorestart: unexpected` の子が稼働中（`RUNNING`）にシグナルで終了したら、`exitcodes` に何を書いていても起動し直す。
`isExpected` は、自分で終了したのでなければ（`!ps.Exited()`）終了コードを見ずに false を返す。`unexpected` はその逆の値を使う（`restart = !ok`）ので、起動し直すことになる。

### 停止シグナルはプロセスグループ全体に送る

停止シグナルも SIGKILL も、子だけでなく、子が作った孫にも直接届く。
起動時の `Setpgid: true` で子を新しいプロセスグループのリーダーにするので、グループの番号は子の pid と同じになる。`syscall.Kill(-pid, sig)` の負の pid は、そのグループの全員に送るという意味。
子だけに送ると、`sh -c` が起動した孫が残ることがある。孫が自分で別のグループに移った場合は届かない。

`stop` は `stopsignal` を送って `stoptime` 秒のタイマーを設定する。タイマーが切れても `STOPPING` のままなら、`case evStopTimeout` が SIGKILL を送る。待っている間もループは止まらないので、シェルは使える。

### 終了するときは、全部の子に同時に停止シグナルを送る

`quit`、Ctrl-D、SIGINT、SIGTERM は、どれも `beginShutdown` を通る。プロンプトで打つ Ctrl-C は、打ちかけの行を消すだけで終了しない。

1. `shutdown` を true にする。これ以後に終了した子は、`autorestart` が `always` でも起動し直さない
2. program 名の順に、それぞれの `stopsignal` を送る。1 つずつ終了を待たないので、かかる時間は最も長い `stoptime` でほぼ決まる
3. `stoptime` を過ぎても残っている子に SIGKILL を送る
4. 全部の子が `STOPPED` / `EXITED` / `FATAL` になったらループを抜け、溜めた出力を書き出し、`msg=exit` を書いて終わる

### 出力の行が混ざらないのは、書き手が 1 つだから

子の出力はパイプで受け、出力ファイル 1 つにつき 1 つの `Sink` が書く。子ごとの `pump` が同じ `Sink` に 1 行ずつ（16 KiB まで）渡し、`Sink` の mutex が順番を守る。

1 つのファイルを `O_APPEND` で開いて複数の子に直接渡すと、行が壊れることがある。
`O_APPEND` が保証するのは、1 回の `write(2)` がファイルの末尾に書かれることまで。python や C の stdio は、行の切れ目に関係なく数 KiB ごとにまとめて書くので、1 行が 2 回の `write(2)` に分かれ、その間に別の子の書き込みが入る。
データは失われず、行の途中に別の行が挟まる。書くのは子なので、taskmasterd の側で mutex を取っても防げない。

### reload は、全部確かめてから反映する

設定の一部だけが反映されることはない。`reload` は次の順に進み、1 か 2 で失敗したら、動いているプロセスに触らずにエラーを返す。

1. `config.Load` で新しい設定を読んで検証する
2. `Diff` で差分を出し、追加・変更した program と `numprocs` を変えた program の `stdout` / `stderr` を全部開く
3. 差分をプロセスに反映する

`exitcodes` の順番だけを変えても起動し直さないのは、読むときに並べ替えて重複を除くから（`ExitCodes.UnmarshalYAML`）。

### イベントログと子の出力は pid で対応づける

イベントログの `msg=spawn` の行に、`id=healthy:0` と `pid=` が並んでいる。
出力ファイルには子が書いたバイト列をそのまま書き、taskmasterd は時刻も名前も足さない。`configs/taskmasterd.yaml` の出力にある `[healthy:<pid>]` は、`scripts/test.sh` が自分で書いている。
pid を書かない program の出力は、ファイルからはどのプロセスのものか分からない。`logs` で見ると、行の先頭に `healthy:0/<pid>` が付く。

### `logs` は出力を見るだけで、子の標準入力にはつながない

`logs` は、`pump` が読んだ行を端末にも流す。`q` か Ctrl-C でプロンプトに戻り、子は動き続ける。
端末が遅くて 1024 行を超えて溜まると、超えた行は端末に出さず、`[... N lines dropped]` と数を出す。端末を待たないので、子は止まらず、出力ファイルには全部の行が残る。

## イベントログ

taskmasterd が「何が起きたか」を `-l` のファイルに 1 行ずつ追記する。標準出力には出さないので、別の端末で `tail -f` して見る。
形式は `log/slog` の Text で、`msg` は固定の語、データは全部 `key=value`。

```
time=2026-10-23T02:26:09.826+09:00 level=INFO msg=signal signal=2 action=shutdown
time=2026-10-23T02:26:09.826+09:00 level=INFO msg=transition id=stubborn:0 from=RUNNING to=STOPPING gen=1 pid=434706 stopsignal=15 stoptime=5 by=shutdown
time=2026-10-23T02:26:14.827+09:00 level=WARN msg=kill id=stubborn:0 gen=1 pid=434706 signal=9 stoptime=5
time=2026-10-23T02:26:14.827+09:00 level=INFO msg=transition id=stubborn:0 from=STOPPING to=STOPPED gen=1 pid=434706 signal=9
```

```sh
tail -f taskmasterd.log                                      # 別端末で流し見る
grep -E 'level=(WARN|ERROR)' taskmasterd.log                 # うまくいっていない行だけ
tac taskmasterd.log | sed '/msg=startup/q' | tac             # 今回の起動ぶんだけ（追記なので前回分も残る）
```

> [!IMPORTANT]
> **イベントログは、設定の `stdout` / `stderr`（子の出力のリダイレクト先）とは別物。**
> 子の出力は下の「子の出力」のとおり出力ファイルにだけ書かれ、イベントログには入らない。
> 2 つをつなぐ鍵は pid（`msg=spawn` の行が pid と `name:index` の対応を持つ）。

`msg` の語彙・属性・レベルの付け方は wiki の[イベントログ](https://github.com/GawinGowin/Taskmaster/wiki/Event-Log)にある。

### syslog への送信

`-syslog-level` を付けて起動し、届いた行を別の端末の `journalctl` で見る（systemd の journal が syslog を受けている機械の場合）。

```sh
./_output/bin/taskmasterd -c <config.yaml> -syslog-level warn

journalctl -f -t taskmasterd -o cat                          # 別の端末で、届くたびに表示する（Ctrl-C で終わる）
journalctl -t taskmasterd -o cat                             # これまでに届いた行を全部見る
```

```
version=0fb20da level=ERROR msg=transition id=earlyexit:0 from=BACKOFF to=FATAL gen=3 retries=3 startretries=2
```

行の先頭は、`time` の代わりに taskmasterd のバージョンになる。届いた時刻も見るときは `-o cat` を外す。
届いた行を Cloud Logging に送る例は [`demo/README.md`](demo/README.md) にある。

## 子の出力

子の fd 1 / 2 は taskmasterd が張ったパイプで、taskmasterd が読んで `stdout` / `stderr` のファイルに書く
（`ls -l /proc/<子の pid>/fd/1` は `pipe:[...]` を指す）。

- **中身は子が書いたバイト列のまま。** プレフィックスも時刻も付けない。JSON を 1 行ずつ吐く program はそのまま読める
- **同じファイルへの書き手は taskmasterd の中の 1 つだけ。** `numprocs` の兄弟、同じ program の `stdout` と `stderr`、
  別の program が同じパスを指しても 1 つにまとめるので、`write(2)` が行の途中で切れる処理系（python や C の stdio はパイプ相手に 8 KiB 単位で書く）でも行が混ざらない
- **ファイルに出るまで最大 200ms 遅れる。** taskmasterd は 64 KiB まで溜めてから書く。終了するときは残りを書き出してから閉じる
- **16 KiB を超える行も欠けずに書く**（読むときは 16 KiB ずつ切るが、ファイルには切れ目を入れない）
- 開くときは追記（`O_APPEND`）。taskmasterd を起動し直しても前回の内容は消えない
- 相対パスは taskmasterd を起動したディレクトリが基準（`workingdir` ではない）
- `stdout` / `stderr` が空ならパイプを張らず、子には `/dev/null` を渡す

## プロセスツリーを見る

taskmasterd が起動した子と、その子が作った孫を木の形で見る。基本形は次の 1 行。

```sh
pstree -pgT $(pgrep -x taskmasterd)
```

```
taskmasterd(631136,631136)-+-bash(631147,631147)---sleep(758419,631147)
                           |-bash(631149,631149)---sleep(758445,631149)
                           |-bash(631159,631159)
```

括弧の中は `(pid,pgid)`。木の段がそのまま役割になる。

| 段 | 何か | 見分け方 |
|---|---|---|
| 根 | taskmasterd 本体 | `pgrep -x taskmasterd` の pid |
| 1 段目 | program のプロセス。`numprocs` 分が 1 本ずつ並ぶ（`healthy:0` `healthy:1` …） | **pid と pgid が同じ**（`Setpgid` で自分のグループのリーダーになっている） |
| 2 段目以降 | 孫。program が自分で作ったもので、taskmasterd は直接は知らない | pgid が 1 段目の pid と同じ = その一族。停止シグナルはグループ宛なので孫まで届く |
| `{taskmasterd}` | Go ランタイムのスレッド（プロセスではない） | `-T` を外すと子と並んで出る |

| オプション | 効果 |
|---|---|
| `-p` | pid を出す |
| `-c` | 同じ形の枝をまとめない。`-p` / `-g` を付ければ自動で効く。pid なしで見る（`pstree -T`）と `numprocs` 分が `4*[bash---sleep]` のように畳まれるので、そのときは足す |
| `-g` | pgid を pid の隣に出す。グループの境界（停止シグナルが届く範囲）が見える |
| `-T` | スレッドを隠す |
| `-a` | 引数も出す（木は縦長の書式になる）。どの設定・どの `-l` で動いているか、子の `cmd` が分かる |
| `-H <pid>` | その pid までの枝を太字で強調する。イベントログで見た pid を木の中で探すとき |
| `-C age` | 起動してからの経過で色分けする（緑 1 分未満・黄 1 時間未満・赤それ以上）。再起動を繰り返している子が緑で目立つ |

> [!NOTE]
> **木には `name:index`（`healthy:0`）は出ない。** taskmasterd は子に名前も環境変数も足さないので、
> `cmd` が同じ program どうしは木の上では区別できない。pid から `name:index` を引くのはイベントログの仕事で、
> `grep -w pid=<pid> taskmasterd.log` で `msg=spawn id=healthy:0 gen=1 pid=<pid>` の行に当たる。
> 設定の `env` で program ごとに違う値を渡しているなら、`ps e -o pid,args -p <pid>` でも見分けられる
> （`scripts/test.sh` は `TM_NAME=healthy` などを渡している）。

`ps` で見るとき:

```sh
ps -o pid,pgid,etime,stat,args --ppid $(pgrep -x taskmasterd)   # 1 段目だけ。etime が短い子は最近（再）起動した
ps -o pid,pgid,etime,args --forest -s $(ps -o sid= -p $(pgrep -x taskmasterd))   # 端末のセッションごと木で
ps -o pid,ppid,pgid,args $(pgrep -g <pgid>)                     # 子 1 本の一族（停止シグナルが届く範囲）
grep -E 'PPid|Umask' /proc/<pid>/status                         # 1 本の親と umask。子の自己申告に頼らずに確かめる
```

> [!NOTE]
> **セッションやプロセスグループでは、taskmasterd の配下だけを絞り込めない。**
> taskmasterd は `setsid` しないので、`ps -s <sid>` では起動した端末のセッション全体が出る。
> 子はそれぞれ自分のプロセスグループを持つので、`pgrep -g <pgid>` で見えるのは子 1 本とその孫だけ。
> 配下全体を見るなら、taskmasterd の pid を起点に `pstree` を使う。

> [!WARNING]
> `ps -g` はプロセスグループでは絞れない（procps ではセッションか実効グループ名で選ぶ）。プロセスグループで選ぶのは `pgrep -g`。

### 残った子を見張る

taskmasterd が SIGKILL やデバッガの停止ボタンで強制終了されると、子を止める処理は動かず、子が残ることがある。
次の 1 行は、親がいなくなった（親の pid が 1 になった）子だけを 2 秒ごとに表示する。見出しの行だけなら、残りは無い。

```sh
watch -n 2 'ps -eo pid,ppid,etime,pcpu,args | awk "NR==1 || (\$2==1 && /scripts\/test\.sh|for n in 1 2 3|__debug_bin|taskmasterd/)"'
```

- 対象は `scripts/test.sh`、`configs/minimal.yaml` の `for` のループ、taskmasterd 本体（デバッガがビルドした `__debug_bin*` を含む）。ほかの `cmd` を使う program は、`/ /` の中に `|` で足す
- 残った子は `kill -TERM -- -<pid>` で止める。pid の前の `-` はプロセスグループ宛の意味で、孫まで届く
- デバッグを終えるときは、停止ボタンの前にプロンプトで `quit` を打てば子は残らない

## 設定ファイル

YAML で書く。1 ファイルにつき 1 つの YAML ドキュメント（`---` で区切った複数ドキュメントは受け付けない）。

```yaml
programs:
  nginx:
    cmd: "/usr/local/bin/nginx -c /etc/nginx/test.conf"
    numprocs: 1
    autostart: true
    autorestart: unexpected
    exitcodes: [0]
    starttime: 5
    startretries: 3
    stopsignal: TERM
    stoptime: 10
    stdout: /tmp/nginx.stdout
    stderr: /tmp/nginx.stderr
    workingdir: /tmp
    umask: 022
    env:
      STARTED_BY: taskmaster
```

### 項目

| キー | 既定値 | 意味 |
|---|---|---|
| `cmd` | （必須） | 起動コマンド。文字列またはリスト（下記） |
| `numprocs` | `1` | 起動しておくプロセス数（1 以上） |
| `autostart` | `true` | taskmaster の起動時に立ち上げるか |
| `autorestart` | `unexpected` | `always` / `never` / `unexpected` |
| `exitcodes` | `[0]` | 期待される終了コード。スカラーでもリストでもよい。値なし（`exitcodes:`）は未指定と同じ `[0]`。`[]` はどの終了も予期しない終了として扱う |
| `starttime` | `1` | 起動成功とみなすまでの稼働秒数 |
| `startretries` | `3` | 起動失敗時の再試行回数 |
| `stopsignal` | `TERM` | 正常停止に使うシグナル。`TERM` `HUP` `INT` `QUIT` `KILL` `USR1` `USR2`（`SIG` 接頭辞と番号も可） |
| `stoptime` | `10` | `SIGKILL` までの待ち秒数 |
| `stdout` / `stderr` | 破棄 | リダイレクト先。**未指定・空なら `/dev/null` に捨てる** |
| `workingdir` | 継承 | 作業ディレクトリ |
| `umask` | 継承 | 8 進で書ける（`022` は 8 進の 22 として読む）。子にだけ効き、taskmasterd 自身の umask は変えない（下記） |
| `env` | なし | 子プロセスに足す環境変数。taskmaster の環境に追加する（同名キーは設定が勝つ） |

未知のキーはエラーになる。設定ミスは起動前に行番号つきで落とす方針。
program 名（`programs:` のキー）に使えるのは英数字と `_` `.` `-` だけで、先頭に `.` や `-` は使えない。
`env` のキーに使えるのは英数字と `_` だけで、先頭に数字は使えない。`=` を含むキーは子から別の変数に見えるため、空のキーと合わせてエラーにする。
キーを YAML のエイリアス（`*name`）やマージキー（`<<: *name`）で書いたときは、展開した後の名前で確かめる。

### `cmd` — 文字列とリスト

```yaml
cmd: "/bin/echo hello world"        # → ["/bin/echo", "hello", "world"]
cmd: ["/bin/echo", "hello world"]   # → ["/bin/echo", "hello world"]（2 要素）
```

- **シェルを介さない。** パイプやリダイレクトが要るなら `cmd: ["sh", "-c", "..."]` と明示的に書く
- 文字列形式は**空白で割るだけ**で、**引用符は解釈しない**。`'` `"` `\` が含まれているとエラーになるので、
  空白を含む 1 個の引数を渡したいときはリスト形式で書く

### 環境変数の展開

`cmd` / `workingdir` / `stdout` / `stderr` / `env` の値で `${VAR}` が展開される。参照先は taskmasterd 自身の環境変数。

```yaml
cmd: "${APP_ROOT}/bin/server"       # 展開される
cmd: ["sh", "-c", "echo $$HOME"]    # $$ はリテラルの $。子のシェルが展開する
env:
  PATH: "${PATH}:/opt/bin"          # 子の環境にだけ効く。cmd を探すのは taskmasterd の PATH
```

- 波括弧なしの `$VAR` も展開する。`$1` や `$?` も変数名 `1` / `?` として引くので、未定義のエラーになる。`$` をそのまま渡したいときは `$$` と書く（`env` の値も同じ）
- `env` に足した `PATH` は、`cmd` を探すときには使われない。`cmd[0]` は taskmasterd 自身の `PATH` から探すので、そこに無いコマンドは絶対パスで書く
- **未定義の変数はエラー**。空文字に化けて意図しないパスを起動するより、起動前に落とす
- 文字列形式では**展開してから空白で分割する**（シェルと同じ順）。展開結果に空白が含まれると
  引数が分かれるので、1 個の引数として渡したいならリスト形式にする
- リスト形式では要素ごとに展開し、**展開結果を分割しない**
- `env` の値から、同じ `env` に書いたほかのキーは参照できない。`TM_A: x` と `TM_B: "${TM_A}"` を並べても、
  `TM_B` は taskmasterd 自身の `TM_A` の値になり、taskmasterd の環境に `TM_A` が無ければ未定義のエラーになる

### `umask` — 子にだけ効かせる

`umask` を書いた program は、taskmasterd が**自分自身をもう一度 exec した「踏み台」**を経由して起動する。
踏み台は umask を設定してから本来のコマンドを exec するだけで、pid・作業ディレクトリ・出力先・プロセスグループはそのまま引き継がれる
（`ps` の子の親は taskmasterd のまま。中間プロセスは残らない）。`umask` を書かなければ踏み台を通らず、taskmasterd の umask を継承する。

コマンドを `PATH` から探すのは踏み台ではなく taskmasterd 側なので、見つからないときは `umask` の有無にかかわらず起動前に失敗する
（イベントログの `err=` に `executable file not found in $PATH`）。`/` を含むパスは探さずに踏み台へ渡すので、ファイルが無ければ踏み台が exec に失敗する。踏み台が exec に失敗したときは、`env(1)` と同じ終了コードで終わる。

| `exitcode=` | 意味 |
|---|---|
| `125` | 踏み台自身の失敗（umask を読めなかった） |
| `126` | 見つかったが起動できない（実行権限が無い、ディレクトリ、実行形式でない） |
| `127` | `/` を含むパスで書いたファイルが無い、`PATH` から探したあとでファイルが消えた、または shebang のインタプリタが無い |

理由は子の `stderr` に `error: __spawn: exec <パス>: <理由>` の 1 行で残る（`stderr` 未指定なら捨てられる）。

## 設定の再読み込み

taskmasterd に SIGHUP を送るか、制御シェルで `reload` と打つと、起動時に `-c` で渡した設定ファイルを読み直す。
設定ファイルのパスは reload では変えられない。

```sh
kill -HUP $(pgrep -x taskmasterd)
```

```
taskmaster> reload
batch: resized (2 -> 4)
newprog: added
oldprog: removed
workers: changed
11 unchanged
```

今の設定と新しい設定を program 名で突き合わせ、program ごとに次のどれかに分けて反映する。

| 種類 | 条件 | 動作 |
|---|---|---|
| added | 新しい設定にだけある | プロセスを作り、`autostart` が true なら起動する |
| removed | 今の設定にだけある | 全プロセスを `stopsignal` → `stoptime` で止め、`status` からはすぐ消える |
| resized | `numprocs` だけが違う | 増えた index は added、減った index は removed と同じに扱う。残る index は再起動しない |
| changed | `numprocs` 以外のどれかが違う | 動いていたプロセスは止めてから新しい設定で起動し直す。止まっていたプロセスは新しい `autostart` に従う |
| unchanged | すべて同じ | 何もしない。pid も変わらない |

- program の名前を変えると、旧名が removed、新名が added になる
- `exitcodes: [2, 0]` と `[0, 2]`、`env:` と `env: {}` は同じ設定として扱い、changed にならない
- 設定ファイルが読めない、検証に通らない、`stdout` / `stderr` を開けないときは、何も反映せずに今の設定のまま動き続ける。シェルには `reload: ERROR (<エラー文>)` を出す
- シェルの応答は反映を始めた時点で返す。changed のプロセスが起動し直したかは `status` か、イベントログの `by=reload` の行で見る

状態ごとの細かい動作は wiki の[設定の再読み込み](https://github.com/GawinGowin/Taskmaster/wiki/Config-Reload)にある。
