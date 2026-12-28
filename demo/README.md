# taskmasterd の通知を Cloud Logging に送るデモ

taskmasterd が `-syslog-level` で同じ機械の syslog に送る通知を Fluent Bit で読み、Google Cloud の Cloud Logging に送る。
通知は journald の journal から読むので、syslog を journald が受け、`/var/log/journal` に保存している Linux で動かす。
コマンドは、断りが無ければリポジトリの直下で実行する。先に `make build` が要る。
nginx と Python の API を taskmasterd で動かすデモは [`web/README.md`](web/README.md) にある。

| ファイル | 役割 |
| --- | --- |
| `send-to-cloud-logging.sh` | `metadata.py` と Fluent Bit を起動し、通知を Cloud Logging に送る |
| `taskmasterd.yaml` | デモ用の program。`healthy` は動き続け、`fails` は `start` すると約 0.5 秒で `FATAL` になる |
| `fluent-bit/` | Fluent Bit の設定。journal から taskmasterd の行だけを読み、`id` や `to` などの項目に分けて送る。ホスト名や実行パスなど、journal が付ける項目は送らない |
| `metadata.py` | `gcloud` で発行した短命トークンを Fluent Bit に渡す |
| `terraform/` | Cloud Logging に書き込むサービスアカウントを作る |

## 通知を送る

先に、下の「サービスアカウントを作る」を済ませる。端末を 2 つ使う（手順 4 で `kill -9` を試すなら 3 つ）。

1. 送信を始める。送るのは準備ができたあとの通知だけなので、`stream processor started` と出るまで待ってから次に進む

   ```sh
   ./demo/send-to-cloud-logging.sh
   ```

2. 別の端末で taskmasterd を起動する

   ```sh
   ./_output/bin/taskmasterd -c demo/taskmasterd.yaml -syslog-level warn
   ```

3. Google Cloud のログ エクスプローラで、次のクエリをストリーミング表示にする

   ```
   logName="projects/<プロジェクト ID>/logs/taskmasterd"
   ```

4. 制御シェルで次のどちらかをすると、ログ エクスプローラに通知が出る

   - `start fails` と打つ。`BACKOFF`（WARN）が 2 件と `FATAL`（ERROR）が 1 件届く
   - `status` で `healthy:0` の pid を調べ、別の端末で `kill -9 <pid>` を実行する。`EXITED`（WARN）が 1 件届き、`healthy:0` は起動し直す

5. デモが終わったら、`send-to-cloud-logging.sh` を Ctrl-C で止める。Fluent Bit のコンテナと `metadata.py` も終わる

> [!WARNING]
> `send-to-cloud-logging.sh` が動いている間は、この機械のどのプログラムも `taskmaster-demo` のトークンを取れる。

## サービスアカウントを作る

`demo/terraform` を適用すると、Cloud Logging にログを書き込めるサービスアカウント `taskmaster-demo` ができる。
鍵は作らず、手元の `gcloud` のログインから、そのサービスアカウントの短命トークンを発行する。

作るものは次の 3 つである。

- サービスアカウント `taskmaster-demo`
- そのサービスアカウントへの `roles/logging.logWriter`（ログの書き込みだけ）
- 自分のアカウントへの `roles/iam.serviceAccountTokenCreator`（`taskmaster-demo` のトークンを発行する許可）

### 実行

`terraform`（1.14 以上）と `gcloud`、state を置く Cloud Storage のバケットが要る。

1. Google Cloud にログインする。1 行目は `gcloud` が、2 行目は Terraform が使う

   ```sh
   gcloud auth login
   gcloud auth application-default login
   ```

2. `demo/terraform` に移り、値を環境変数に入れる。以降の手順は、同じ端末で続ける

   ```sh
   cd demo/terraform
   export TF_VAR_project_id="<プロジェクト ID>"
   export TF_VAR_impersonator="user:$(gcloud config get account)"
   export TFSTATE_BUCKET="<tfstate のバケット名>"
   ```

   `TF_VAR_impersonator` は、トークンを発行してよい人を指定する。先頭の `user:` が無いとエラーになる。

3. サービスアカウントを作る

   ```sh
   terraform init -backend-config="bucket=$TFSTATE_BUCKET"
   terraform plan     # 追加が 3 件、変更と削除が 0 件になるはず
   terraform apply
   ```

   state は、バケットの `taskmaster-demo` という prefix に置く。

### 確認

`demo/terraform` で次を実行し、`ok` が出ればトークンを発行できている。権限が効くまで数分かかることがある。

```sh
gcloud auth print-access-token --impersonate-service-account="$(terraform output -raw service_account_email)" >/dev/null && echo ok
```

## 片付け

「実行」の手順 2 のとおりに環境変数を入れた端末で、`demo/terraform` から次を実行すると、サービスアカウントと 2 つの権限が消える。

```sh
terraform destroy
```
