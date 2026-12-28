#!/usr/bin/env python3
"""nginx の後ろで動く、標準ライブラリだけで書いた小さな JSON API。

  GET /api/health  {"status": "ok", "pid": ..., "uptime": ...}
  GET /api/time    {"now": "2026-12-28T12:34:56+09:00"}
  GET /api/env     taskmasterd が env で渡した値（APP_NAME）と、自分の pid / pgid

アクセスログは 1 行 1 JSON で stdout に出す。
SIGTERM を受けたら受付を止めて終了コード 0 で終わる。taskmasterd の外から SIGTERM を送ったときは、
0 が exitcodes に含まれるので、autorestart: unexpected では起動し直さない。
`stop api` で止めたときは、終了コードも autorestart も関係なく STOPPED になる。
"""

import argparse
import json
import os
import signal
import sys
import threading
import time
from datetime import datetime
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

STARTED = time.monotonic()


class Handler(BaseHTTPRequestHandler):
    server_version = "taskmaster-web-demo"

    def do_GET(self):
        routes = {
            "/api/health": lambda: {
                "status": "ok",
                "pid": os.getpid(),
                "uptime": round(time.monotonic() - STARTED, 1),
            },
            "/api/time": lambda: {"now": datetime.now().astimezone().isoformat(timespec="seconds")},
            "/api/env": lambda: {
                "app_name": os.environ.get("APP_NAME"),
                "pid": os.getpid(),
                "pgid": os.getpgid(0),
                "cwd": os.getcwd(),
            },
        }
        route = routes.get(self.path.split("?", 1)[0])
        if route is None:
            self.send_json(404, {"error": "not found", "path": self.path})
        else:
            self.send_json(200, route())

    def send_json(self, status, body):
        data = (json.dumps(body, ensure_ascii=False) + "\n").encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json; charset=utf-8")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def log_message(self, fmt, *args):
        # リクエスト行を読めないと、headers が無いまま呼ばれる
        headers = getattr(self, "headers", None) or {}
        print(json.dumps({
            "time": datetime.now().astimezone().isoformat(timespec="milliseconds"),
            "client": headers.get("X-Forwarded-For", self.client_address[0]),
            "request": self.requestline,
            "msg": fmt % args,
        }, ensure_ascii=False))


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--host", default="127.0.0.1")
    parser.add_argument("--port", type=int, default=8001)
    args = parser.parse_args()

    server = ThreadingHTTPServer((args.host, args.port), Handler)

    def on_term(signum, _frame):
        print(f"received signal {signum}, shutting down", file=sys.stderr)
        # shutdown() は serve_forever() と別のスレッドから呼ぶ必要がある
        threading.Thread(target=server.shutdown).start()

    signal.signal(signal.SIGTERM, on_term)
    signal.signal(signal.SIGINT, on_term)

    print(f"listening on {args.host}:{args.port}", file=sys.stderr)
    server.serve_forever()
    server.server_close()


if __name__ == "__main__":
    main()
