/**
 * Server-rendered admin console.
 *
 * Every server-provided value is HTML-escaped. The page has no external
 * resources: CSS and JS are both emitted with a per-request CSP nonce, and the
 * CSP deliberately contains no `unsafe-inline`. Client-side rendering uses
 * `textContent`/`createElement` so order data is never parsed as HTML.
 */

export function escapeHtml(value: unknown): string {
  return String(value ?? "")
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
    .replace(/"/g, "&quot;")
    .replace(/'/g, "&#39;");
}

export interface AdminConsoleInput {
  nonce: string;
  actor: string;
  environment: string;
}

export interface OrderCursorStack {
  cursors: Array<string | null>;
  index: number;
}

export function createOrderCursorStack(): OrderCursorStack {
  return { cursors: [null], index: 0 };
}

export function advanceOrderCursorStack(
  stack: OrderCursorStack,
  nextCursor: string | null,
): OrderCursorStack {
  if (!nextCursor) return stack;
  const cursors = [
    ...stack.cursors.slice(0, stack.index + 1),
    nextCursor,
  ];
  return { cursors, index: cursors.length - 1 };
}

export function previousOrderCursor(
  stack: OrderCursorStack,
): { stack: OrderCursorStack; cursor: string | null } | null {
  if (stack.index <= 0) return null;
  const index = stack.index - 1;
  return {
    // Drop the forward history when navigating backwards. A later "next"
    // click refetches the same cursor and appends it again.
    stack: {
      cursors: stack.cursors.slice(0, index + 1),
      index,
    },
    cursor: stack.cursors[index] ?? null,
  };
}

export function buildVerificationActionBody(
  paymentChoice: string,
): {
  action: "set_verification";
  payment_confirmed?: boolean;
} {
  if (paymentChoice === "true") {
    return { action: "set_verification", payment_confirmed: true };
  }
  if (paymentChoice === "false") {
    return { action: "set_verification", payment_confirmed: false };
  }
  // "preserve" intentionally omits the field so the server retains the
  // existing payment confirmation instead of forcing it to true.
  return { action: "set_verification" };
}

export function isOptimisticLockConflict(error: {
  code?: unknown;
} | null | undefined): boolean {
  return error?.code === 40901;
}

export function adminConsoleHeaders(nonce: string): Record<string, string> {
  const csp = [
    "default-src 'none'",
    "base-uri 'none'",
    "object-src 'none'",
    "frame-ancestors 'none'",
    "img-src 'self' data:",
    `style-src 'nonce-${nonce}'`,
    `script-src 'nonce-${nonce}'`,
    "connect-src 'self'",
    "form-action 'self'",
  ].join("; ");

  return {
    "content-type": "text/html; charset=utf-8",
    "content-security-policy": csp,
    "x-content-type-options": "nosniff",
    "cache-control": "no-store",
    "referrer-policy": "no-referrer",
  };
}

const CONSOLE_SCRIPT = `
(function () {
  "use strict";

  ${createOrderCursorStack.toString()}
  ${advanceOrderCursorStack.toString()}
  ${previousOrderCursor.toString()}
  ${buildVerificationActionBody.toString()}
  ${isOptimisticLockConflict.toString()}

  var apiBase = "/__admin/api";
  var state = {
    orderCursor: null,
    orderNextCursor: null,
    orderLimit: 20,
    orderPages: createOrderCursorStack(),
    selectedOrder: null,
    selectedVersion: null
  };

  function $(id) { return document.getElementById(id); }

  function el(tag, attrs, children) {
    var node = document.createElement(tag);
    if (attrs) {
      Object.keys(attrs).forEach(function (key) {
        if (key === "class") {
          node.className = attrs[key];
        } else if (key === "text") {
          node.textContent = attrs[key];
        } else if (key.slice(0, 2) === "on" && typeof attrs[key] === "function") {
          node.addEventListener(key.slice(2), attrs[key]);
        } else if (attrs[key] !== null && attrs[key] !== undefined) {
          node.setAttribute(key, attrs[key]);
        }
      });
    }
    (children || []).forEach(function (child) {
      if (child === null || child === undefined) return;
      if (typeof child === "string" || typeof child === "number") {
        node.appendChild(document.createTextNode(String(child)));
      } else {
        node.appendChild(child);
      }
    });
    return node;
  }

  function message(container, text, isError) {
    container.textContent = text || "";
    container.className = isError ? "msg error" : "msg ok";
  }

  async function api(path, options) {
    var opts = options || {};
    var headers = { "Accept": "application/json" };
    if (opts.body !== undefined) {
      headers["Content-Type"] = "application/json";
    }
    if (Number.isInteger(opts.expectedVersion) && opts.expectedVersion >= 0) {
      headers["If-Match"] = String(opts.expectedVersion);
    }
    var res = await fetch(apiBase + path, {
      method: opts.method || "GET",
      headers: headers,
      body: opts.body !== undefined ? JSON.stringify(opts.body) : undefined,
      credentials: "same-origin"
    });
    var data = null;
    var text = await res.text();
    if (text) {
      try { data = JSON.parse(text); } catch (e) { data = { raw: text }; }
    }
    if (!res.ok) {
      var err = new Error((data && data.error && data.error.message) || ("HTTP " + res.status));
      err.status = res.status;
      err.code = data && data.error ? data.error.code : null;
      throw err;
    }
    return data;
  }

  function fmt(value) {
    return value === null || value === undefined || value === "" ? "—" : String(value);
  }

  async function loadConfig() {
    var box = $("config-body");
    try {
      var cfg = await api("/config");
      $("env-badge").textContent = cfg.environment;
      function fillSelect(id, selected) {
        var select = $(id);
        select.innerHTML = "";
        cfg.allowed_scenarios.forEach(function (name) {
          select.appendChild(el("option", { value: name, text: name }));
        });
        select.value = selected;
      }
      fillSelect("default-scenario", cfg.default_scenario);
      fillSelect("next-scenario", "manual");

      var queue = $("queue-list");
      queue.innerHTML = "";
      if (!cfg.next_scenario.length) {
        queue.appendChild(el("li", { class: "muted", text: "（空）" }));
      } else {
        cfg.next_scenario.forEach(function (entry, index) {
          queue.appendChild(el("li", {
            text: (index + 1) + ". " + entry.scenario +
              (entry.params && Object.keys(entry.params).length
                ? " " + JSON.stringify(entry.params)
                : "")
          }));
        });
      }
      message($("config-msg"), "配置已加载", false);
    } catch (err) {
      message($("config-msg"), err.message, true);
    }
  }

  function orderRow(order) {
    return el("tr", { "data-order": order.order_no }, [
      el("td", { text: order.order_no }),
      el("td", { text: fmt(order.plan_type) }),
      el("td", { text: order.status }),
      el("td", { text: String(order.step_index) }),
      el("td", { text: String(order.state_version) }),
      el("td", { text: order.manual_override ? "是" : "否" }),
      el("td", { text: fmt(order.email_masked) }),
      el("td", { text: fmt(order.card_key_masked) }),
      el("td", { text: fmt(order.updated_at) })
    ]);
  }

  async function loadOrders(cursor, options) {
    var opts = options || {};
    if (opts.resetStack) {
      state.orderPages = createOrderCursorStack();
    }
    var body = $("orders-body");
    body.innerHTML = "";
    try {
      var qs = "?limit=" + state.orderLimit;
      if (cursor) qs += "&cursor=" + encodeURIComponent(cursor);
      var data = await api("/orders" + qs);
      state.orderCursor = cursor || null;
      state.orderNextCursor = data.next_cursor;
      data.orders.forEach(function (order) {
        body.appendChild(orderRow(order));
      });
      $("orders-next").disabled = !data.has_more;
      $("orders-prev").disabled = state.orderPages.index <= 0;
      message($("orders-msg"), "共 " + data.orders.length + " 条（本页）", false);
    } catch (err) {
      message($("orders-msg"), err.message, true);
    }
  }

  function detailField(label, value) {
    return el("div", { class: "field" }, [
      el("span", { class: "label", text: label }),
      el("span", { class: "value", text: fmt(value) })
    ]);
  }

  async function loadDetail(orderNo) {
    state.selectedOrder = orderNo;
    state.selectedVersion = null;
    var panel = $("order-detail");
    panel.innerHTML = "";
    try {
      var data = await api("/orders/" + encodeURIComponent(orderNo));
      var o = data.order;
      state.selectedVersion = Number(o.state_version);
      var head = el("div", { class: "detail-head" }, [
        el("h3", { text: "订单 " + o.order_no }),
        el("span", { class: "badge", text: o.status })
      ]);
      panel.appendChild(head);

      var grid = el("div", { class: "grid" });
      [
        ["套餐", o.plan_type],
        ["步骤", o.step_index],
        ["版本", o.state_version],
        ["手动覆盖", o.manual_override ? "是" : "否"],
        ["支付确认", o.payment_confirmed ? "是" : "否"],
        ["核验状态", o.verification_state],
        ["核验原因", o.verification_reason],
        ["失败原因", o.failure_reason],
        ["场景", o.scenario],
        ["邮箱（脱敏）", o.email_masked],
        ["CDK（脱敏）", o.card_key_masked],
        ["创建时间", o.created_at],
        ["更新时间", o.updated_at],
        ["完成时间", o.finished_at]
      ].forEach(function (pair) {
        grid.appendChild(detailField(pair[0], pair[1]));
      });
      panel.appendChild(grid);

      var actions = el("div", { class: "actions" });
      var advance = el("button", { type: "button", text: "推进一步", "data-action": "advance" });
      var success = el("button", { type: "button", text: "设为成功", "data-action": "success" });
      var failed = el("button", { type: "button", text: "设为失败", "data-action": "failed" });
      var verify = el("button", { type: "button", text: "设为待核验", "data-action": "verification" });
      var resume = el("button", { type: "button", text: "解锁：继续脚本", "data-action": "resume" });
      var resetStep = el("button", { type: "button", text: "解锁：重置到步骤", "data-action": "reset_step" });
      var release = el("button", { type: "button", class: "danger", text: "释放 CDK", "data-action": "release" });
      [advance, success, failed, verify, resume, resetStep, release].forEach(function (b) {
        actions.appendChild(b);
      });
      panel.appendChild(actions);

      var paymentChoice = el("select", { id: "verification-payment" }, [
        el("option", { value: "preserve", text: "保持原支付确认状态" }),
        el("option", { value: "true", text: "已支付" }),
        el("option", { value: "false", text: "未支付" })
      ]);
      panel.appendChild(el("div", { class: "inline" }, [
        el("label", { text: "核验时的支付状态：" }),
        paymentChoice
      ]));

      var stepInput = el("input", {
        type: "number", min: "0", step: "1", value: "0",
        id: "reset-step-input", placeholder: "目标 step"
      });
      panel.appendChild(el("div", { class: "inline" }, [
        el("label", { text: "重置步骤值：" }), stepInput
      ]));

      var audit = el("pre", { class: "json" });
      audit.textContent = "请求日志（最近 50 条）:\n" +
        (data.logs.length ? JSON.stringify(data.logs, null, 2) : "（无）");
      panel.appendChild(audit);

      panel.dataset.orderNo = orderNo;
      message($("detail-msg"), "详情已加载", false);
    } catch (err) {
      message($("detail-msg"), err.message, true);
    }
  }

  async function mutate(path, body, msgEl, options) {
    var opts = options || {};
    var payload = body || {};
    if (Number.isInteger(opts.expectedVersion) && opts.expectedVersion >= 0) {
      payload.expected_version = opts.expectedVersion;
    }
    try {
      var data = await api(path, {
        method: "POST",
        body: payload,
        expectedVersion: opts.expectedVersion
      });
      if (data && data.order && Number.isInteger(data.order.state_version)) {
        state.selectedVersion = Number(data.order.state_version);
      }
      message(msgEl, "操作成功", false);
      if (!opts.skipOrderRefresh && state.selectedOrder) {
        await loadDetail(state.selectedOrder);
        await loadOrders(state.orderCursor);
      }
      if (!opts.skipConfigRefresh) await loadConfig();
    } catch (err) {
      if (isOptimisticLockConflict(err)) {
        message(
          msgEl,
          "版本冲突（40901）：订单已被其他操作更新，正在刷新最新详情与列表；请基于新版本重新操作。",
          true
        );
        if (!opts.skipOrderRefresh && state.selectedOrder) {
          await loadDetail(state.selectedOrder);
          await loadOrders(state.orderCursor);
        }
      } else {
        message(msgEl, err.message + (err.code ? "（" + err.code + "）" : ""), true);
      }
    }
  }

  async function loadLogs() {
    try {
      var data = await api("/logs?limit=50");
      var body = $("logs-body");
      body.innerHTML = "";
      data.logs.forEach(function (row) {
        body.appendChild(el("tr", {}, [
          el("td", { text: String(row.id) }),
          el("td", { text: fmt(row.route_name) }),
          el("td", { text: String(row.http_status) }),
          el("td", { text: fmt(row.biz_code) }),
          el("td", { text: fmt(row.order_no) }),
          el("td", { text: fmt(row.scenario) }),
          el("td", { text: fmt(row.step_index) }),
          el("td", { text: fmt(row.created_at) })
        ]));
      });
    } catch (err) {
      message($("logs-msg"), err.message, true);
    }
  }

  function bind() {
    $("save-default").addEventListener("click", function () {
      var scenario = $("default-scenario").value;
      mutate("/config/default-scenario", { scenario: scenario }, $("config-msg"));
    });

    $("enqueue").addEventListener("click", function () {
      var scenario = $("next-scenario").value;
      var rawParams = $("next-params").value.trim();
      var params = {};
      if (rawParams) {
        try {
          params = JSON.parse(rawParams);
        } catch (e) {
          message($("config-msg"), "参数必须是合法 JSON", true);
          return;
        }
      }
      mutate("/config/next-scenario", { scenario: scenario, params: params }, $("config-msg"));
    });

    $("orders-body").addEventListener("click", function (event) {
      var row = event.target.closest("tr[data-order]");
      if (row) loadDetail(row.getAttribute("data-order"));
    });

    $("orders-next").addEventListener("click", function () {
      if (!state.orderNextCursor) return;
      state.orderPages = advanceOrderCursorStack(
        state.orderPages,
        state.orderNextCursor
      );
      loadOrders(state.orderNextCursor);
    });
    $("orders-prev").addEventListener("click", function () {
      var previous = previousOrderCursor(state.orderPages);
      if (!previous) return;
      state.orderPages = previous.stack;
      loadOrders(previous.cursor);
    });

    $("order-detail").addEventListener("click", function (event) {
      var button = event.target.closest("button[data-action]");
      if (!button || !state.selectedOrder) return;
      var action = button.getAttribute("data-action");
      var no = state.selectedOrder;
      var path = "/orders/" + encodeURIComponent(no);
      var body = {};
      if (action === "advance") path += "/advance";
      else if (action === "success") { path += "/state"; body.action = "set_success"; }
      else if (action === "failed") { path += "/state"; body.action = "set_failed"; }
      else if (action === "verification") {
        path += "/state";
        body = buildVerificationActionBody(
          $("verification-payment").value
        );
      }
      else if (action === "resume") { path += "/unlock"; body.mode = "resume"; }
      else if (action === "reset_step") {
        path += "/unlock";
        body.mode = "reset_to_step";
        var step = parseInt($("reset-step-input").value, 10);
        if (!Number.isInteger(step) || step < 0) {
          message($("detail-msg"), "请输入合法的非负 step", true);
          return;
        }
        body.step = step;
      } else if (action === "release") {
        var cdk = window.prompt("列表仅显示脱敏 CDK；请粘贴要释放的完整 CDK：");
        if (!cdk) return;
        path = "/cdk-claims/" + encodeURIComponent(cdk.trim()) + "/release";
        body = {};
      }
      mutate(path, body, $("detail-msg"), {
        expectedVersion: state.selectedVersion
      });
    });

    $("reset-form").addEventListener("submit", function (event) {
      event.preventDefault();
      var confirm = $("reset-confirm").checked;
      var force = $("reset-force").checked;
      var backupId = $("reset-backup").value.trim();
      if (!confirm) {
        message($("reset-msg"), "请勾选确认", true);
        return;
      }
      if (force && !backupId) {
        message($("reset-msg"), "强制清理必须填写备份 ID", true);
        return;
      }
      mutate("/reset", {
        confirm: true,
        force: force,
        backup_id: backupId || undefined,
        keep_audit: $("reset-keep-audit").checked
      }, $("reset-msg"), {
        skipOrderRefresh: true,
        skipConfigRefresh: true
      }).then(function () {
        state.selectedOrder = null;
        state.selectedVersion = null;
        $("order-detail").innerHTML = "";
        return loadOrders(null, { resetStack: true });
      }).then(loadConfig);
    });

    $("export-masked").addEventListener("click", function () {
      window.location.href = apiBase + "/export";
    });
    $("export-reveal").addEventListener("click", function () {
      if (!window.confirm("明文导出将包含原始邮箱与 CDK，并会被审计。确认继续？")) return;
      window.location.href = apiBase + "/export?reveal=true&confirm=true";
    });
  }

  bind();
  loadConfig();
  loadOrders(null);
  loadLogs();
})();
`;

export function renderAdminConsole(input: AdminConsoleInput): string {
  const actor = escapeHtml(input.actor);
  const environment = escapeHtml(input.environment);
  const nonce = escapeHtml(input.nonce);

  return [
    "<!doctype html>",
    '<html lang="zh-CN">',
    "<head>",
    '<meta charset="utf-8">',
    '<meta name="viewport" content="width=device-width, initial-scale=1">',
    "<title>商户 Mock 管理台</title>",
    `<style nonce="${nonce}">`,
    "body{font:14px/1.5 -apple-system,BlinkMacSystemFont,'Segoe UI',sans-serif;margin:0;background:#f5f6f8;color:#1f2430}",
    "header{background:#1f2430;color:#fff;padding:14px 24px;display:flex;gap:16px;align-items:center}",
    "header h1{font-size:16px;margin:0}",
    ".badge{background:#33405c;border-radius:10px;padding:2px 10px;font-size:12px}",
    "main{padding:20px 24px;max-width:1280px;margin:0 auto;display:grid;gap:18px}",
    "section{background:#fff;border:1px solid #e3e6ec;border-radius:8px;padding:16px}",
    "h2{font-size:15px;margin:0 0 12px}",
    "table{border-collapse:collapse;width:100%;font-size:12px}",
    "th,td{border-bottom:1px solid #eef0f4;padding:6px 8px;text-align:left;vertical-align:top;max-width:260px;word-break:break-all}",
    "th{color:#5b6472;background:#fafbfc}",
    "tr[data-order]{cursor:pointer}",
    "tr[data-order]:hover{background:#f3f6ff}",
    "select,input,textarea,button{font:inherit;padding:6px 8px;border:1px solid #c9cfdb;border-radius:6px;background:#fff}",
    "textarea{width:100%;min-height:70px;font-family:ui-monospace,Menlo,monospace}",
    "button{cursor:pointer;background:#2f6fed;color:#fff;border-color:#2f6fed}",
    "button.danger{background:#c0392b;border-color:#c0392b}",
    "button:disabled{opacity:.5;cursor:not-allowed}",
    ".row{display:flex;gap:10px;flex-wrap:wrap;align-items:center;margin:8px 0}",
    ".field-grow{flex:1}",
    ".table-wrap{overflow:auto}",
    ".detail-gap{margin-top:16px}",
    ".form-gap{margin-top:12px}",
    ".actions{display:flex;gap:8px;flex-wrap:wrap;margin:12px 0}",
    ".grid{display:grid;grid-template-columns:repeat(auto-fill,minmax(260px,1fr));gap:8px}",
    ".field{border:1px solid #eef0f4;border-radius:6px;padding:6px 8px;background:#fafbfc}",
    ".label{display:block;color:#6b7280;font-size:11px}",
    ".value{word-break:break-all}",
    ".msg{font-size:12px;margin:8px 0;min-height:16px}",
    ".msg.error{color:#c0392b}.msg.ok{color:#1e7d46}",
    ".muted{color:#8a93a3}",
    ".json{background:#1f2430;color:#d7dde8;padding:10px;border-radius:6px;overflow:auto;max-height:280px;font-size:11px}",
    ".inline{display:flex;gap:8px;align-items:center;margin-top:8px}",
    "code{background:#f0f2f6;padding:1px 4px;border-radius:4px}",
    "</style>",
    "</head>",
    "<body>",
    "<header>",
    "<h1>商户 Mock 管理台</h1>",
    `<span class="badge" id="env-badge">${environment}</span>`,
    `<span class="muted">当前身份：<code id="actor">${actor}</code></span>`,
    "</header>",
    "<main>",

    "<section>",
    "<h2>全局配置</h2>",
    '<div class="row">',
    '<label>默认场景 <select id="default-scenario"></select></label>',
    '<button type="button" id="save-default">保存默认场景</button>',
    "</div>",
    '<div class="row">',
    '<label>下一笔场景 <select id="next-scenario"></select></label>',
    "</div>",
    '<div class="row"><label class="field-grow">参数 JSON（可选）',
    '<textarea id="next-params" placeholder=\'{"pendingQueries":2}\'></textarea>',
    "</label></div>",
    '<div class="row"><button type="button" id="enqueue">加入一次性队列</button></div>',
    "<div><strong>当前队列</strong><ul id=\"queue-list\"></ul></div>",
    '<div class="msg" id="config-msg"></div>',
    "</section>",

    "<section>",
    "<h2>订单</h2>",
    '<div class="row">',
    '<button type="button" id="orders-prev">上一页</button>',
    '<button type="button" id="orders-next">下一页</button>',
    '<span class="muted">点击行查看详情与操作；列表默认脱敏。</span>',
    "</div>",
    '<div class="msg" id="orders-msg"></div>',
    '<div class="table-wrap"><table>',
    "<thead><tr>",
    "<th>订单号</th><th>套餐</th><th>状态</th><th>步</th><th>版本</th>",
    "<th>手动</th><th>邮箱</th><th>CDK</th><th>更新时间</th>",
    "</tr></thead>",
    '<tbody id="orders-body"></tbody>',
    "</table></div>",
    '<div id="order-detail" class="detail-gap"></div>',
    '<div class="msg" id="detail-msg"></div>',
    "</section>",

    "<section>",
    "<h2>请求日志（最近 50 条）</h2>",
    '<div class="msg" id="logs-msg"></div>',
    '<div class="table-wrap"><table>',
    "<thead><tr><th>ID</th><th>路由</th><th>HTTP</th><th>业务码</th>",
    "<th>订单</th><th>场景</th><th>步</th><th>时间</th></tr></thead>",
    '<tbody id="logs-body"></tbody>',
    "</table></div>",
    "</section>",

    "<section>",
    "<h2>导出与重置</h2>",
    '<div class="row">',
    '<button type="button" id="export-masked">导出脱敏 JSON</button>',
    '<button type="button" id="export-reveal" class="danger">明文导出（二次确认并审计）</button>',
    "</div>",
    '<form id="reset-form" class="form-gap">',
    '<div class="row"><label><input type="checkbox" id="reset-confirm"> 我确认执行 reset（清空订单/CDK/幂等/日志）</label></div>',
    '<div class="row"><label><input type="checkbox" id="reset-force"> 强制清理（仍有未结束订单或活跃 CDK 时）</label></div>',
    '<div class="row"><label>备份 ID <input id="reset-backup" type="text" placeholder="强制 reset 必填"></label></div>',
    '<div class="row"><label><input type="checkbox" id="reset-keep-audit"> 保留历史 admin_actions（默认仅保留本次 reset 审计）</label></div>',
    '<div class="row"><button type="submit" class="danger">执行 reset</button></div>',
    '<div class="msg" id="reset-msg"></div>',
    "</form>",
    "</section>",

    "</main>",
    `<script nonce="${nonce}">${CONSOLE_SCRIPT}</script>`,
    "</body>",
    "</html>",
  ].join("\n");
}
