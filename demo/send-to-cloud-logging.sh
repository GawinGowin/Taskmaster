#!/usr/bin/env bash
# taskmasterd の通知を journal から読み、Cloud Logging に送る。Ctrl-C で止める
set -euo pipefail

demo=$(cd "$(dirname "$0")" && pwd)
account=$(cd "$demo/terraform" && terraform output -raw service_account_email)
project=${account#*@}
project=${project%%.*}

python3 "$demo/metadata.py" "$project" "$account" &
metadata=$!
trap 'kill "$metadata" 2>/dev/null || true' EXIT

# Fluent Bit は起動するときにトークンを取るので、先に発行できることを確かめる
curl -fsS -o /dev/null --retry 3 --retry-delay 1 --retry-connrefused -H 'Metadata-Flavor: Google' \
  http://127.0.0.1:18080/computeMetadata/v1/instance/service-accounts/default/token
kill -0 "$metadata"

docker run --rm --network host \
  --mount "type=bind,source=$demo/fluent-bit,target=/cfg,readonly" \
  --mount type=bind,source=/var/log/journal,target=/journal,readonly \
  fluent/fluent-bit:5.2.2 -c /cfg/fluent-bit.conf
