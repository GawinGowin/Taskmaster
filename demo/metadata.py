#!/usr/bin/env python3
"""Fluent Bit に、gcloud で発行した短命トークンを渡すメタデータサーバー

usage: metadata.py <project-id> <service-account-email>
"""
import json
import subprocess
import sys
from http.server import BaseHTTPRequestHandler, HTTPServer

if len(sys.argv) != 3:
    sys.exit(__doc__)
PROJECT, SERVICE_ACCOUNT = sys.argv[1:]
BASE = "/computeMetadata/v1"
VALUES = {
    BASE + "/project/project-id": PROJECT,
    BASE + "/instance/zone": "projects/0/zones/local",
    BASE + "/instance/id": "0",
}


def token():
    # gcloud の警告とエラーにはプロジェクト ID が入るので、端末に出さない
    out = subprocess.run(
        ["gcloud", "auth", "print-access-token", "--impersonate-service-account=" + SERVICE_ACCOUNT],
        check=True, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True).stdout.strip()
    # gcloud は残り時間を出さないので、実際の 1 時間より短く伝えて取り直させる
    return json.dumps({"access_token": out, "expires_in": 300, "token_type": "Bearer"})


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        path = self.path.split("?")[0]
        if self.headers.get("Metadata-Flavor") != "Google":
            self.reply(403)
        elif path in VALUES:
            self.reply(200, VALUES[path])
        elif path.startswith(BASE + "/instance/service-accounts/") and path.endswith("/token"):
            try:
                self.reply(200, token())
            except subprocess.CalledProcessError:
                print("トークンを発行できない。README の「確認」を実行する", file=sys.stderr)
                self.reply(500)
        else:
            self.reply(404)

    def reply(self, code, body=""):
        self.send_response(code)
        self.send_header("Metadata-Flavor", "Google")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body.encode())


try:
    HTTPServer(("127.0.0.1", 18080), Handler).serve_forever()
except KeyboardInterrupt:
    pass
