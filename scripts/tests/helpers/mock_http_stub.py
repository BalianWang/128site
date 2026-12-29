#!/usr/bin/env python3
"""Minimal HTTP fixture server for verify/cleanup shell self-tests.

Usage: mock_http_stub.py <routes.json> <requests.jsonl>

routes.json:
{
  "routes": [
    {"method": "GET", "path": "/__health", "status": 200, "body": {...}},
    {"method": "GET", "path": "/api/v1/x", "query": {"plan": ["mock001"]},
     "status": 200, "body": {...}}
  ],
  "default": {"status": 404, "body": {"code": 40400}}
}

Every request (method/path/query/selected headers/parsed JSON body) is
appended as one JSON object to requests.jsonl. The server binds 127.0.0.1:0
and prints a single "PORT=<n>" line to stdout, then serves until killed.
This is a test-only fixture; it never contacts the network.
"""

import json
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, urlparse


def main() -> int:
    if len(sys.argv) != 3:
        print("usage: mock_http_stub.py <routes.json> <requests.jsonl>", file=sys.stderr)
        return 2

    with open(sys.argv[1], "r", encoding="utf-8") as handle:
        config = json.load(handle)
    requests_log = sys.argv[2]
    routes = config.get("routes", [])
    default = config.get("default", {"status": 404, "body": {"code": 40400}})

    class Handler(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def log_message(self, fmt: str, *args) -> None:  # silence stderr
            return

        def _record(self, method: str, path: str, query: dict, headers: dict, body):
            record = {
                "method": method,
                "path": path,
                "query": query,
                "headers": headers,
                "body": body,
            }
            with open(requests_log, "a", encoding="utf-8") as log:
                log.write(json.dumps(record, ensure_ascii=False) + "\n")

        def _send_json(self, status: int, body) -> None:
            if isinstance(body, dict) and isinstance(body.get("raw"), str):
                raw = body["raw"].encode("utf-8")
                self.send_response(status)
                self.send_header("Content-Type", "text/plain; charset=utf-8")
                self.send_header("Content-Length", str(len(raw)))
                self.send_header("Cache-Control", "no-store")
                self.end_headers()
                self.wfile.write(raw)
                return
            if not isinstance(body, (bytes, bytearray)):
                body = json.dumps(body, ensure_ascii=False).encode("utf-8")
            self.send_response(status)
            self.send_header("Content-Type", "application/json; charset=utf-8")
            self.send_header("Content-Length", str(len(body)))
            self.send_header("Cache-Control", "no-store")
            self.end_headers()
            self.wfile.write(body)

        def _handle(self, method: str) -> None:
            parsed = urlparse(self.path)
            query = parse_qs(parsed.query)
            headers = {k.lower(): v for k, v in self.headers.items()}

            raw_body = b""
            length = int(self.headers.get("Content-Length", "0") or "0")
            if length > 0:
                raw_body = self.rfile.read(length)
            body = None
            if raw_body:
                try:
                    body = json.loads(raw_body.decode("utf-8"))
                except (UnicodeDecodeError, json.JSONDecodeError):
                    body = {"_raw": raw_body.decode("utf-8", "replace")}

            self._record(method, parsed.path, query, headers, body)

            match = None
            for route in routes:
                if route.get("method", "GET") != method:
                    continue
                if route.get("path") != parsed.path:
                    continue
                wanted = route.get("query")
                if wanted:
                    ok = True
                    for key, values in wanted.items():
                        actual = query.get(key, [])
                        if isinstance(values, str):
                            values = [values]
                        if not any(v in actual for v in values):
                            ok = False
                            break
                    if not ok:
                        continue
                elif query:
                    # 未声明 query 的精确路径路由不应匹配带查询串的请求；
                    # 否则 ?keyword=... 会错误命中无搜索参数的商品列表夹具。
                    continue
                match = route
                break

            if match is None:
                self._send_json(default.get("status", 404), default.get("body", {}))
                return
            self._send_json(match.get("status", 200), match.get("body", {}))

        def do_GET(self) -> None:
            self._handle("GET")

        def do_POST(self) -> None:
            self._handle("POST")

        def do_PUT(self) -> None:
            self._handle("PUT")

        def do_DELETE(self) -> None:
            self._handle("DELETE")

    server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    print(f"PORT={server.server_address[1]}", flush=True)
    server.serve_forever()
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
