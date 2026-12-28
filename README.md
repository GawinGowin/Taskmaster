# Taskmaster

設定ファイルに書かれたプログラムを子プロセスとして起動し、生かし続ける監視デーモン
（supervisord 相当）。フォアグラウンドに留まり、制御シェルから状態を見たり start / stop したりできる。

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
- `configs/web.yaml` — nginx（:8080）と python の API（`configs/web/app.py`、:8001）を動かして Web サーバーとして公開する例。`mise run web` で起動する（nginx は別途インストールが要る）

`python3 scripts/check-defense.py` は、ディフェンスで試される操作（子の kill、起動しないプロセス、大量の出力、変な入力、起動し直したあとの上キーの履歴、Ctrl-D / `quit` / SIGTERM での終了）を、
`configs/taskmasterd.yaml` で起動した taskmasterd に擬似端末越しに打って確かめる。先に `make build` が要る。約 1 分半かかる。

`make e2e` は、taskmasterd を子プロセスとして起動し、`status` の出力とイベントログで次を確かめる（`test/e2e.py`、約 1 分）。
`configs/taskmasterd.yaml` の 12 program が全部起動すること、reload で変えていない program の pid が変わらないこと、program の追加と削除、`numprocs` だけの増減、`cmd` の変更で止めてから起動し直すこと、壊れた設定を読ませても今の設定のまま動き続けること。
`noisy` の出力が 1 時間・1 日でどれだけディスクを使うかの試算も出す。`make e2e E2E_ARGS='resize cmd'` でシナリオを選べる。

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
（イベントログの `err=` に `executable file not found in $PATH`）。踏み台が exec に失敗したときは、`env(1)` と同じ終了コードで終わる。

| `exitcode=` | 意味 |
|---|---|
| `125` | 踏み台自身の失敗（umask を読めなかった） |
| `126` | 見つかったが起動できない（実行権限が無い、ディレクトリ、実行形式でない） |
| `127` | 探したあとでファイルが消えた、または shebang のインタプリタが無い |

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
