# nginx と Python の API を監視するデモ

taskmasterd で nginx と Python の API を動かし、API を止めたり `kill` したりしたときの変化を、ブラウザと制御シェルで見る。
コマンドはリポジトリの直下で実行する。先に `make build` が要る。

ブラウザは nginx（`127.0.0.1:8080`）につなぐ。nginx は、`/api/` を API（`127.0.0.1:8001`）に渡し、それ以外は `public/` のファイルを返す。

| ファイル | 役割 |
| --- | --- |
| `taskmasterd.yaml` | デモ用の program。`api` と `nginx` は動き続け、`smoke` は `start` すると nginx 越しにページと API を読んで終わる |
| `app.py` | API。標準ライブラリだけで動く |
| `nginx.conf` | nginx の設定 |
| `public/index.html` | API の応答を 2 秒ごとに取り直して表示するページ |

## 用意するもの

`python3` と `nginx` が要る。nginx は、次のどちらかで用意する。

- `mise` を使う。「動かす」の手順 1 のコマンドが、初回に nginx 1.31.11 を入れてから起動する。約 160 MB 使う。`sudo` は要らない
- apt で入れる（Debian や Ubuntu）。`sudo apt install nginx` を実行する

> [!NOTE]
> apt で入れると、nginx が systemd のサービスとしても起動する。デモには使わないので、要らなければ `sudo systemctl disable --now nginx` で止める。

## 動かす

端末を 2 つ使う。

1. taskmasterd を起動し、`status` で `nginx:0` が `RUNNING` になるまで約 5 秒待つ

   ```sh
   # mise を使うとき
   mise exec conda:nginx@1.31.11 -- ./_output/bin/taskmasterd -c demo/web/taskmasterd.yaml -l logs/web.log

   # apt で nginx を入れたとき
   ./_output/bin/taskmasterd -c demo/web/taskmasterd.yaml -l logs/web.log
   ```

2. ブラウザで `http://127.0.0.1:8080/` を開く。`API: up` と、API の `pid` が出る

3. 制御シェルで `stop api` と打つ。ページは `down (503)` に変わり、`start api` で戻る

4. 別の端末で、ページに出ている `pid` に `kill -9 <pid>` を実行する。シグナルで死んだので taskmasterd が起動し直し、ページの `pid` が変わる

5. 新しい `pid` に、`-9` を付けずに `kill <pid>` を実行する。API は終了コード 0 で終わり、0 は `exitcodes` に含まれるので起動し直さない。`status` は `EXITED`、ページは `down (503)` のままになり、`start api` で戻る

6. 制御シェルで `start smoke` と打つ。`logs/web-smoke.out` に、ページと API の応答が書かれる

7. `quit` で終える。nginx と API も止まる

> [!WARNING]
> nginx の master process には `kill -9` を送らない。残った worker process が 8080 番を使い続け、起動し直した nginx は `FATAL` になる。
> 送ってしまったら、`pkill -f 'nginx: worker process'` で worker process を止めてから `start nginx` と打つ。この `pkill` は、同じユーザーで動くほかの nginx の worker process も止める。

## ログを見る

イベントログは `logs/web.log`、各 program の出力は `logs/web-*.out` と `logs/web-*.err` に出る。

```sh
tail -F logs/web.log logs/web-nginx.out logs/web-nginx.err logs/web-api.out logs/web-api.err
```

## 通知を Cloud Logging に送る

[`demo/README.md`](../README.md) の手順で `send-to-cloud-logging.sh` を先に起動しておき、手順 1 のコマンドに `-syslog-level warn` を付ける。
手順 4 の `kill -9` で、`EXITED`（WARN）が 1 件届く。手順 5 の `kill` は予期した終了（INFO）なので届かない。
