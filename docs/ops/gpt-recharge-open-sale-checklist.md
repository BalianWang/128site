# 订阅充值开售前检查清单（真付联调 · Plus ¥128）

> 配套 runbook：`docs/ops/gpt-recharge-breaker-runbook.md`（§4 受权开售、§5 熔断恢复）。
> 一键脚本：`scripts/gpt-recharge-open-sale.sh`（部署后在 VPS `/opt/dujiao-next/scripts/` 下执行）。
> 原则：**不放宽任何闸门**。开售 = 显式开关 + 供应商契约版本 + 熔断关闭 + 运行条件全过，
> 缺一条即停售；任何一步失败就停下，不要"再试一次绕过去"。

## 0. 前置事实（开售前必须全部成立）

| 项 | 口径 | 现状 |
| --- | --- | --- |
| 商品 | 专用 `gpt_recharge` 商品（新商品 `chatgpt-recharge`，id=3），启用 | ✅ 已建 |
| 四档 SKU | `PLUS`/128、`PRO5`/658、`PRO20`/1088、`PRO50`/3088，全部启用 | ✅ 已建（sku_id 3/4/5/6） |
| 旧商品 | `chatgpt-plus`(id=1)、`probe-001`(id=2) 下架，不删除、不改历史 | ✅ 已下架 |
| 配置 `gpt_recharge.product_id` | `"3"` | ✅ 已改 |
| 配置 `merchant_base_url` | `https://admin-lm.zdhxylc.shop/api/v1` | ✅ 已改 |
| 配置 `merchant_contract_version` | `zdhxylc-merchant-v1` | ✅ 已改 |
| 配置 `merchant_api_key` | 上游发给新的商户 key（只写 `config.yml`，0600） | ⏳ 待写入 |
| 配置 `submit_allowed` | `true`（否则运行条件不放行） | ⏳ 待改 |
| 卡密库存 | 至少 1 张 `PLUS-` 真实 CDK，`available=1` | ⏳ 待导入 |
| 熔断 | `open=false`（部署播种 `open=true`，必须受权恢复一次） | ⏳ 待恢复 |
| 开售开关 | `enabled=true`（默认关闭） | ⏳ 待开启 |

## 1. 写凭据（0600，不回显）

```bash
cd /opt/dujiao-next
umask 077
cp -p config.yml config.yml.bak-$(date -u +%Y%m%dT%H%M%SZ)
# 用编辑器写入 merchant_api_key，不要用 echo 拼到命令行历史里
#   确认：merchant_base_url / merchant_contract_version / submit_allowed: true / product_id: "3"
ls -l config.yml            # 必须是 -rw-------
docker compose up -d app
```

验证（任一不过就停）：

```bash
docker inspect dujiao-next-app-1 --format 'health={{.State.Health.Status}} restarts={{.RestartCount}}'
curl -s -o /dev/null -w 'health=%{http_code}\n' http://127.0.0.1:6682/health
curl -s http://127.0.0.1:6682/ready
docker logs --tail 200 dujiao-next-app-1 2>&1 | grep -icE '"level":"(error|fatal)"|panic'   # 期望 0
```

## 2. 连通性（只读，不建单、不消耗积分）

- 优先：上游文档允许的只读查询（例如按不存在的订单号批量查询）。
- 若**必须建单**才能验证 key，先停下回报，不擅自产生真实订单或积分消耗。

## 3. 导入 CDK（FIFO 首张）

```bash
# 码体从文件读，不落到命令行历史与日志
printf '%s\n' '<CDK>' > /root/cdk-plus.txt && chmod 600 /root/cdk-plus.txt
/opt/dujiao-next/scripts/gpt-recharge-open-sale.sh import-card --sku PLUS --file /root/cdk-plus.txt --note "真付联调首批"
rm -f /root/cdk-plus.txt
```

期望：`status_code=0`，库存 `PLUS available=1`，码体只以掩码出现（形如 `PLUS-DCEL…TF7`）。
幂等：同一张码重复导入会被指纹去重拒绝。

## 4. 受权解除熔断（审计先落库）

```bash
/opt/dujiao-next/scripts/gpt-recharge-open-sale.sh recover-breaker --reason "部署播种 open=true，按 runbook §5 恢复"
```

期望：`open=false`、`opened_at` 清空；审计表有 `gpt_recharge.breaker.recover` 记录。
**不要**手改 DB 的 `gpt_recharge_submit_breaker` 行。

## 5. 打开开售开关

```bash
/opt/dujiao-next/scripts/gpt-recharge-open-sale.sh open-sale --reason "真付联调 Plus ¥128"
```

期望：
- 审计落 `gpt_recharge.sale_switch`（operator / reason / enabled=true）；
- 日志出现结构化事件 `gpt_recharge_sale_switch_changed`；
- 脚本末尾打印的 `status` 里 `plans` 恰好四档：PLUS 128 / PRO5 658 / PRO20 1088 / PRO50 3088。

## 6. 开闸后自检（不下单）

- [ ] `GET /api/v1/gpt-recharge/plans` 只有四档，价格与 spec §16.1 一致，`saleable=true`；
- [ ] `GET /api/v1/public/products` 不含 `chatgpt-plus`、`probe-001`；
- [ ] 空 session 提交 `POST /api/v1/gpt-recharge/sessions {"session":""}` → 400；
- [ ] 库存 `available=1`（PLUS），`reserved=0`；
- [ ] 观察 5 分钟日志：无 5xx、无 `40022`/`40012` 连击；熔断保持 `open=false`；
- [ ] **账号核验在岗**：日志无 `gpt_recharge_account_probe_disabled`（该行是 error 级 = 充值单会被全拒）；
- [ ] 用一个**仍在订阅有效期**的 session 试一次下单：必须被拒且 HTTP 状态码是 `503` 或 body `status_code=400`（按原因而定），**绝不能建单**；
- [ ] 用一个 **free** 账号 session 试一次：应正常建单进支付（真付则按第 7 节走）。

## 7. 买家侧操作（用户自己付款，我们不代点）

1. 打开 <https://128plus.com/recharge>；
2. 选 **Plus（¥128）**；
3. 粘贴自己的 ChatGPT `session`（chatgpt.com/api/auth/session 的整段 JSON 或其中 accessToken）；
4. 提交会话 → 生成订单（30 分钟有效，自提交起算）；
5. **停在付款页**，由用户本人完成支付宝付款。

付款完成后进入履约观察：订单 `order_no`、上游提交、查询、核销、`consumed` 擦除、库存扣减。

## 8. 回滚

```bash
# 只关闸（最快，立即生效）
/opt/dujiao-next/scripts/gpt-recharge-open-sale.sh close-sale --reason "联调中止"

# 回上一版镜像
cd /opt/dujiao-next
sed -i 's|dujiao-next:19e4399c|dujiao-next:df89d90d|' docker-compose.yml
docker compose up -d app

# 配置回退（今天的两份备份）
config.yml.bak-merchant-20261227   # 改 merchant_base_url 之前
config.yml.bak-preswitch-*        # 改 product_id / contract_version 之前
```

库备份（`backups/`）：`dujiao.db.bak-df89d90d-20261227T083706Z`（部署前）、
`dujiao.db.bak-presku-20261227T100818Z`（建 SKU 前）。两者 `integrity_check=ok`。

## 9. 禁止事项

- 不直写 `settings` 行解熔断、不直写开售开关；
- 不为了出目录而放宽目录过滤或价格校验；
- 不用造出来的 CDK、不预占库存做测试单；
- 不在日志、回执、部署记录、聊天里出现 CDK 明文或商户 key 明文（一律掩码）。