# internal/bilibili

B 站分享链接（`b23.tv` / `BV` / `av`）解析器，供适配器入站归一化与 Kernel 按需回源共享，拉取视频元信息、高赞热评并无时长截断上传原片至 BlobStore。

## 文件索引

- `resolver.go` — `Resolver` 核心实现（不跟随重定向解析 `b23.tv`、`buvid` Cookie 刷新、元数据/热评/MP4 原片拉取与 6 小时结果缓存）。
- `resolver_test.go` — 基于进程内 `httptest` 服务的元数据、热评、原片上传、缓存命中与 `302 Location` 防 412 单测。
