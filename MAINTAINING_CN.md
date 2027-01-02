# Multica CN 维护手册

本文件给维护者和后续接手会话使用。目标是让 `multica-cn` 分支持续跟上游保持可控同步，同时稳定承接用户反馈。

## 分支角色

| 分支 | 用途 |
| --- | --- |
| `main` | 上游 `multica-ai/multica` 的干净镜像，不直接写 CN 代码 |
| `upstream-sync` | 每周同步上游时的临时分支，用来解决冲突和验证 |
| `multica-cn` | CN 集成分支，fork 默认展示分支 |
| `feat/*` / `fix/*` | 日常功能、修复分支，通过 PR 合入 `multica-cn` |

## 自动化维护

仓库已配置 GitHub Actions：

- **CN CI**（`.github/workflows/cn-ci.yml`）
  - 触发：推送到 `multica-cn`、针对 `multica-cn` 的 PR、手动触发。
  - 内容：Go 编译、CN 相关后端测试、前端 typecheck / 定向测试 / Web 构建。
- **CN Daily Maintenance**（`.github/workflows/cn-daily-maintenance.yml`）
  - 每天 20:17（Asia/Shanghai）运行。
  - 检查上游新 Release；有新版时创建/更新 `upstream-sync` 提醒 Issue。发布说明命中安全漏洞、破坏性变更、数据丢失或严重崩溃等关键词时，自动标记 `priority-high` 并列出命中片段，提醒优先评估是否需要提前同步；普通版本只记录、不自动合并，攒到周六批次处理。
  - 自动归集最近 24 小时的 Issue 和评论，更新 `[反馈归集] Multica CN 每日待处理`，并给无标签 Issue 补 `needs-triage`。
  - 上游贡献板块只初筛 `open` 且他人最新回复晚于我们最新回复的 Issue / PR，只列编号和完整原标题，不展示英文原文；每日 20:47 本地维护任务用中文写明“中文说明”和“需要你做什么”，并剔除仅通知、已解决、无需回复项。
- **CN Weekly Maintenance**（`.github/workflows/cn-weekly-maintenance.yml`）
  - 每周六 16:27（Asia/Shanghai）运行。
  - 创建 `[每周维护] 上游同步与反馈处理 (YYYY-MM-DD)` 任务 Issue，列出上游新提交和待处理反馈，并提醒优先评估 `priority-high` 上游同步 Issue。

自动化只负责检测、归集和建任务，**不会自动合并上游、自动改代码或自动发版**。

## 每周同步上游

1. 确认工作区干净，拉取最新引用：

   ```powershell
   git fetch origin main
   git fetch fork multica-cn
   ```

2. 从 `multica-cn` 创建同步分支并合并上游：

   ```powershell
   git checkout multica-cn
   git checkout -b upstream-sync
   git merge --no-edit origin/main
   ```

3. 解决冲突，重点关注：
   - `server/migrations/` 上游迁移编号；CN 专属迁移只放 `server/migrations_cn/`，不要再写入 `server/migrations/`
   - `packages/core/api/*`
   - `packages/views/locales/*`
   - `server/cmd/server/router.go`
   - `server/internal/daemon/*`
   - 运行时 provider 与用量统计文件

4. 本地验证（按改动范围至少执行）：

   ```powershell
   # 后端
   cd server
   go build ./cmd/server
   go build ./cmd/migrate
   go test -count=1 ./internal/migrations
   go test -count=1 ./internal/vpnconfig
   go test -count=1 ./pkg/agent -run 'Test(Doubao|ParseDoubao|FormatDoubao|Workbuddy|WorkBuddy|ParseWorkbuddy|NormalizeWorkBuddy|ProviderModelMetadata|.*RateLimit)'
   go test -count=1 ./internal/daemon -run 'Test(VpnGate|StartupMayProceedWithoutRuntimes|DurationUntilNextLocalMidnight|ParseDshModelCatalogFrame|ProbeDshModelCatalog|ParseCodexLoginStatus|ParseGrokModelsOutput|ParseAntigravityModelsOutput|ParseMuseUsageOutput|OutputMentionsAuthFailure)'

   # 前端
   cd ..
   pnpm --filter @multica/core typecheck
   pnpm --filter @multica/views typecheck
   pnpm --filter @multica/core exec vitest run runtimes/rate-limits.test.ts
   pnpm --filter @multica/views exec vitest run voice/use-web-voice.test.tsx voice/voice-ui.test.tsx runtimes/components/usage-section.test.tsx runtimes/components/rate-limit-section.test.tsx agents/components/agent-row-actions.test.tsx settings/components/settings-page.test.tsx
   ```

5. 合并回 `multica-cn`，推送并等待 GitHub CN CI 通过。
6. 更新 `.github/upstream-sync.json` 的 `commit`、`release_tag`、`synced_at`。
7. 推送 `multica-cn` 到 fork；如果同步过程中有值得记录的变更，在发布说明中列清楚。

## CN 数据库迁移通道

- 上游迁移固定放 `server/migrations/`，数字编号由上游维护；CN 专属迁移独立放 `server/migrations_cn/`，避免同步上游时撞号。
- CN 迁移命名固定为 `cn_0001_<描述>.up.sql` / `cn_0001_<描述>.down.sql`，编号由 CN 自己递增，`schema_migrations.version` 保留 `cn_` 前缀，和上游版本字符串天然隔离。
- 执行顺序：`up` 先跑完上游迁移再跑 CN 迁移；`down` 先回滚 CN 迁移再回滚上游迁移。server readiness 会同时检查两条通道的版本。
- 旧 CN 迁移 `1059_runtime_profile_add_doubao` / `1060_runtime_profile_add_workbuddy` 已合并为 `cn_0001_runtime_profile_add_doubao_workbuddy`；已部署库升级时会重新执行一次幂等约束迁移，旧的 `schema_migrations` 记录保留但不再作为必需版本。
- 同步上游时仍需检查上游是否修改了 `runtime_profile_protocol_family_check` 等共享约束；如有变化，在新的 CN 迁移里按最新上游白名单重新追加 CN 运行时。

## Windows 发布资产

CN Release 的 Windows 资产由本机脚本打包，不依赖 GitHub Actions：

```powershell
# 在 Windows 本机运行；需要 Node 22 / pnpm / Go，脚本会自动使用项目 tools\go
pwsh -File scripts\windows-release-assets.ps1 -Tag v0.18.0-cn.2 -SkipInstall
# 构建并上传到对应 GitHub Release（脚本会替换同名资产）
pwsh -File scripts\windows-release-assets.ps1 -Tag v0.18.0-cn.2 -SkipInstall -Upload
```

产出（`dist/windows-release/<tag>/assets/`）：

- CLI：`multica-cli-<version>-windows-{amd64,arm64}.zip` 与兼容旧命名的 `multica_windows_{amd64,arm64}.zip`
- `checksums.txt`：覆盖上述 4 个 CLI 压缩包，格式与上游一致
- 桌面端：`multica-desktop-<version>-windows-{x64,arm64}.exe`、对应 `.blockmap`、`latest.yml`、`latest-arm64.yml`

桌面端使用 `--publish never` 构建，并由脚本把 publish owner/repo 覆盖为 `qiubin110-sys/multica-cn`，避免安装包更新源指向官方仓库。仅覆盖 Windows；macOS、Linux、Docker、Helm 和 Homebrew 暂不在该流程内。

## 日常反馈处理

- 用户反馈统一走 GitHub Issues，模板在 `.github/ISSUE_TEMPLATE/`。
- 标签约定：
  - `bug`：确认的缺陷
  - `enhancement`：功能建议
  - `needs-triage`：等待分拣
  - `upstream-sync`：上游同步相关
  - `maintenance`：分支维护任务
  - `triage`：每日反馈归集
- 每周优先处理：崩溃 / 数据错误 / 运行时完全不可用 / 安全问题；其它问题集中排期。
- 涉及账号 token、Cookie、密钥、个人路径的内容不要公开贴在 Issue；引导用户脱敏。

## 发布节奏

- 版本号建议：`vX.Y.Z-cn.N`，例如 `v0.17.4-cn.1`，每次 CN 修复递增 `N`。
- 发布节拍：官方实际 Release 集中在工作日北京时间 17:00–18:30；每日检测与本地维护安排在 20:00 后（每日检测 20:17、本地维护任务 20:47），每周六同步任务提前至 16:27，给上游同步和验证留出约 4 小时 20 分钟缓冲。
- 上游版本通常每天发布多个小版本；CN 不逐版本追更，普通更新按周六集中同步和发版，只有安全漏洞、破坏性迁移或严重崩溃等高优先级更新由每日检测标记 `priority-high` 后评估是否提前同步。
- 发布前必须 CN CI 通过，并在 release notes 中写清：
  - 基于哪个上游版本/提交
  - 本版本 CN 改动
  - 数据库迁移和升级注意事项（如有）
  - 已知问题
- 安全漏洞、严重崩溃、国内客户端升级导致不可用时随时 hotfix。

## 保护边界

- 保留原始 `LICENSE`、`NOTICE`、Multica 品牌和界面版权归属信息；不要移除或替换 Multica Logo/产品名。
- 本机 VPN 代理设置仅适用于本机部署 / 本地客户端，不适用于公开托管 SaaS。
- 不提交个人本机路径、账号、token、Cookie、`.env`、`server/server.exe` 等本地文件。
- 不修改用户本机代理软件配置（例如任意 VPN 客户端配置/代码）。
- 自动化只做检测和归集；合并上游、修改代码、发布版本需要经过 CI 和人工确认。
