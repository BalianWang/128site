#!/usr/bin/env python3
"""cleanup 远端订单分页/reset 行为的本地受控 Mock。

用法：orders_mock_server.py <request-log-jsonl> <scenario>
场景：
  terminal_first   第 1 页终态且 has_more=true；第 2 页有 pending（阻塞）
  page2_500        第 1 页正常；第 2 页 HTTP 500
  cursor_loop      游标 c1 在第 2 页重复返回（循环保护）
  two_pages_ok     第 1 页终态；第 2 页空且 has_more=false（正常穷尽）
  empty            始终返回空的末页信封
仅记录请求方法/路径/查询/请求头，不记录任何响应密钥。
"""
import json
import sys
from http.server import BaseHTTPRequestHandler, HTTPServer
from urllib.parse import parse_qs, urlparse

LOG_PATH = sys.argv[1]
SCENARIO = sys.argv[2] if len(sys.argv) > 2 else "empty"

TERMINAL = {"order_no": "MOCK-TERMINAL-1", "status": "success"}
PENDING = {"order_no": "MOCK-PENDING-2", "status": "pending"}


def page(orders, has_more, cursor=None, status=200):
    body = {
        "orders": orders,
        "has_more": has_more,
        "next_cursor": cursor if has_more else None,
        "limit": 100,
    }
    return status, json.dumps(body).encode("utf-8")


def response_for(parsed, query):
    path = parsed.path
    cursor = (query.get("cursor", [None])[0] or "")
    if path == "/__admin/api/orders":
        if SCENARIO == "page2_500":
            if cursor == "c1":
                return 500, b'{"error":{"code":"internal","message":"boom"}}'
            return page([TERMINAL], True, "c1")
        if SCENARIO == "cursor_loop":
            if cursor == "c1":
                return page([PENDING], True, "c1")
            return page([TERMINAL], True, "c1")
        if SCENARIO == "terminal_first":
            if cursor == "c1":
                return page([PENDING], False)
            return page([TERMINAL], True, "c1")
        if SCENARIO == "two_pages_ok":
            if cursor == "c1":
                return page([], False)
            return page([TERMINAL], True, "c1")
        return page([], False)
    if path == "/__admin/api/reset":
        return 200, json.dumps({
            "ok": True,
            "counts": {
                "orders": 0, "cdk_claims": 0,
                "idempotency_records": 0, "request_logs": 0,
            },
        }).encode("utf-8")
    return 404, b'{"error":{"code":"not_found"}}'


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def _send(self, status, body):
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        parsed = urlparse(self.path)
        query = parse_qs(parsed.query)
        record = {
            "method": "GET",
            "path": parsed.path,
            "query": query,
            "headers": {k.lower(): v for k, v in self.headers.items()},
        }
        with open(LOG_PATH, "a", encoding="utf-8") as handle:
            handle.write(json.dumps(record, ensure_ascii=False) + "\n")
        status, body = response_for(parsed, query)
        self._send(status, body)

    def do_POST(self):
        length = int(self.headers.get("Content-Length", "0") or "0")
        raw = self.rfile.read(length)
        parsed = urlparse(self.path)
        record = {
            "method": "POST",
            "path": parsed.path,
            "query": parse_qs(parsed.query),
            "headers": {k.lower(): v for k, v in self.headers.items()},
            "body_keys": sorted(list(json.loads(raw).keys())) if raw else [],
        }
        with open(LOG_PATH, "a", encoding="utf-8") as handle:
            handle.write(json.dumps(record, ensure_ascii=False) + "\n")
        status, body = response_for(parsed, parse_qs(parsed.query))
        self._send(status, body)


server = HTTPServer(("127.0.0.1", 0), Handler)
print(f"PORT={server.server_address[1]}", flush=True)
server.serve_forever()
