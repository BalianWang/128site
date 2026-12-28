/**
 * 会话输入框 placeholder 里那段示例会话。
 *
 * 为什么单独放在这里而不是塞进 i18n：vue-i18n 会把消息里的 `{...}` 当插值语法，
 * 一整段 JSON 进去会直接把语言包编译坏；而且三语共用同一份示例（只有前面的引导语不同），
 * 放在常量里天然只有一份，不会出现三种语言各写一遍、各自漂移的情况。
 *
 * 数据全部假化：UUID 是全零形态的示例值、邮箱在 example.com、token 只保留 header 开头 + `…`，
 * 签名/密文是字面量 fake-*。它永远只能当"形状参考"，粘进去也换不出任何账号。
 * 凭据只在买家的页面内存里过一遍，这里不涉及任何真实会话。
 */
export const SESSION_SAMPLE_JSON =
  '{"WARNING_BANNER":"…","accessToken":"eyJhbGciOiJSUzI1NiIsImtpZCI6IkVYQU1QTEUiLCJ0eXAiOiJKV1QifQ.eyJzdWIiOiJleGFtcGxlIn0.fake-signature","account":{"id":"00000000-0000-4000-8000-000000000000","planType":"free","structure":"personal"},"user":{"id":"user-example","email":"example@example.com","name":"Example User","idp":"google-oauth2"},"authProvider":"openai","expires":"2027-03-28T04:26:37.825Z","sessionToken":"eyJhbGciOiJkaXIi…"}'

/**
 * placeholder 里能直接看见的那一截：整段 JSON 在 375 宽下要十几行，塞进 placeholder 会被裁成
 * 半截 token（读起来像乱码）。所以 placeholder 只放「示例开头」，末尾用 `…` 收口，
 * 完整形态由输入框下面那个「查看示例」展开显示（同一个常量，不另写一份）。
 */
export const SESSION_SAMPLE_PREVIEW = `${SESSION_SAMPLE_JSON.slice(0, 96)}…`
