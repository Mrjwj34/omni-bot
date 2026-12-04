# web/src/lib/stores

基于 Svelte 5 Runes（`.svelte.ts`）的前端全局响应式状态仓库目录。

## 文件索引

- `auth.svelte.ts` — WebUI 静态密钥鉴权状态仓库（检测门禁状态、登录/登出与 401 自动锁定）。
- `realtime.svelte.ts` — `/ws` JSON-RPC 2.0 自动重连客户端、`ui.subscribe` 订阅管理与实时 PAD/Run/事件流 `$state` 仓库。
