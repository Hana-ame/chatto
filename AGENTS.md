# Instructions for Agents

Read this file first. It contains rules for the complete repository.

## Product Boundaries And Instruction Routing

This repository has two independent products and an incubating shared-framework
boundary:

- **Chatto** is the chat server, bundled client, CLI, and existing public
  protocols. Unless a path is explicitly Authling-owned or shared, existing
  repository content belongs to Chatto.
- **Authling** is the independent identity-provider product under `authling/`.
  It is not a Chatto component, runtime unit, feature, or deployment mode.
- **Runling** is the independent TypeScript workflow and agent orchestrator
  under `packages/runling/`. It includes a library, CLI, and web console. It
  uses the root pnpm workspace and has its own version, CI job, and npm release.
  Keep its public APIs and runtime independent of Chatto and Authling.
- **Shared framework code** is application-neutral event-sourcing, JetStream
  client, background job, embedded NATS, data-cryptography, rate-limiting, and
  configuration-loading machinery intended for consumption by both products.
  The independently versioned but unstable modules live under `pkg/events/`,
  `pkg/jetstreamutil/`, `pkg/jobs/`, `pkg/natsruntime/`, `pkg/datacrypto/`,
  `pkg/ratelimit/`, and `pkg/appconfig/`.

Authling is in this repository temporarily. It provides the second application
needed to extract and validate the shared framework. Move Authling to its own
repository when the shared boundary is stable. Do not describe this repository
as its permanent home. Do not add coupling that makes this move more difficult.

### Chatto Client And Bundled Frontend

Chatto has one client: `@chatto/client` in `packages/chatto-client/`. The
bundled frontend in `apps/frontend/`, the example bots in `examples/`, and
third-party bots and frontends use it. See ADR-111.

- Ask: does a bot or a different frontend need this behavior to use Chatto
  correctly? If yes, put it in `@chatto/client`, also when only the bundled
  frontend uses it now. If no, put it in the frontend.
- The frontend uses the client. The client never calls into the frontend.
- Use the `chatto-client-placement` skill before you add code to either, or
  move code between them.

## Prime Directives

- Use ASD-STE100 Simplified Technical English for all new or changed documentation (repository and public documentation!) Find the canonical vocabulary in [`docs/GLOSSARY.md`](docs/GLOSSARY.md).
- The nearest applicable `AGENTS.md` controls path-specific guidance. Root rules still apply when nested guidance is more specific.
- Before you propose or start a design change, read the ADRs and FDRs of the area. Start at [`docs/adr/INDEX.md`](docs/adr/INDEX.md) and [`docs/fdr/INDEX.md`](docs/fdr/INDEX.md). Open each ADR and FDR that a comment in the code you read names. Search the tests for the symbols that you will change: a test can keep a rule on purpose. In the proposal, name the records and the tests that you read. A proposal without these names is not complete.
- Do not reserve protobuf field numbers or names for fields introduced and removed within the same unmerged branch or PR. Remove those fields without reservations. Compare with the target branch to distinguish these fields from existing fields, which remain subject to the normal compatibility rules.
- Add code documentation for public APIs and important fields, functions, types, invariants, and lifecycle behavior. Future maintainers must not have to infer this information from call sites.
- Keep tests and documentation up to date when changing behavior.
- Run verification that can find regressions in the changed area.
- Do not use `t.Parallel()`. Tests in each Go package run one at a time.
  Let Go build and test different packages with its default concurrency.
- Never claim full verification when only a partial signal was run.
- Never silence lint, type, vet, or Svelte warnings as a routine fix. Fix the cause; discuss rare scoped exceptions before adding them.
- Never log PII: no raw login names, display names, email addresses, submitted auth identifiers, OAuth/OIDC provider subjects, tokens, passwords, auth codes, reset links, raw IPs, or full query strings.

## Current Project Status

- Chatto is public, self-hosted, pre-1.0 software with real user data and mixed versions in use.
- Follow ADR-045 and `proto/AGENTS.md` for public and persisted protocol compatibility.
- Chatto 0.5 includes breaking public API changes. Public API and frontend
  compatibility with earlier versions is not a priority for this release.
  Preserve upgrades from pre-0.5 servers. Keep persisted protobufs backward
  compatible where feasible.
- Increase Chatto's minimum connectable server version only as a **last resort**,
  including during alpha and beta releases. A new release, API change, or
  simpler implementation alone does not justify an increase. First consider
  a compatible API design, use of the existing server contract, or deferring
  the new dependency. Do not add complex compatibility layers merely to avoid
  an increase.
- Before increasing the connection threshold, document the exact incompatibility, why
  reasonable alternatives are insufficient, and the oldest server release
  that meets the requirement. Include this evidence and the required upgrade
  action in the PR. Set the minimum to that release, not automatically to the
  current release. See [FDR-031](docs/fdr/FDR-031-client-server-compatibility-discovery.md).
- Any value change to `MINIMUM_SUPPORTED_SERVER_VERSION` requires the PR label
  `server-compatibility:full-support`. Any value change to
  `MINIMUM_CONNECTABLE_SERVER_VERSION` requires
  `server-compatibility:connection-floor`. This includes decreases. Changes to
  both require both labels. Explain each change in the PR. Labels do not waive
  compatibility tests or the justification required for a connection-threshold
  increase.

## Additional Agent Rules & Context

- [README.md](README.md) — general project overview.
- [packages/runling/README.md](packages/runling/README.md) — Runling APIs,
  development commands, and release setup.
- [packages/runling/AGENTS.md](packages/runling/AGENTS.md) — Runling instructions
  and the feature requirements to read before changing behavior.
- [packages/runling/docs/README.md](packages/runling/docs/README.md) — Runling-owned
  ADRs, FDRs, and API guides. Runling records have their own numbering.
- [packages/chatto-client/AGENTS.md](packages/chatto-client/AGENTS.md) — the
  framework-neutral Chatto client: what belongs in it, stores, realtime
  projection, sessions, reactivity, and its Svelte adapter.
- [examples/botto/README.md](examples/botto/README.md) — Botto, the example
  Chatto bot that uses Runling, Pi, and `@chatto/client`.
- [authling/AGENTS.md](authling/AGENTS.md) — mandatory Authling product,
  architecture, documentation, security, and testing rules.
- [authling/docs/README.md](authling/docs/README.md) — Authling-owned ADR, FDR,
  architecture, and glossary entry points.
- [pkg/events/AGENTS.md](pkg/events/AGENTS.md) — shared event-framework module
  boundary, compatibility, and verification rules.
- [pkg/jetstreamutil/AGENTS.md](pkg/jetstreamutil/AGENTS.md) — shared
  JetStream client helpers: key-value leader reads, retried provisioning, and
  conflict classification.
- [pkg/jobs/AGENTS.md](pkg/jobs/AGENTS.md) — shared durable job queue and
  effect adapter: job facts, worker, retries, job view, retention, and module
  boundary.
- [pkg/natsruntime/AGENTS.md](pkg/natsruntime/AGENTS.md) — shared embedded-NATS
  lifecycle module boundary and verification rules.
- [pkg/ratelimit/AGENTS.md](pkg/ratelimit/AGENTS.md) — shared rate limiter with
  named buckets: local and shared backends, NATS load rules, and module
  boundary.
- [pkg/datacrypto/AGENTS.md](pkg/datacrypto/AGENTS.md) — shared authenticated
  encryption and key-wrapping boundary and verification rules.
- [pkg/appconfig/AGENTS.md](pkg/appconfig/AGENTS.md) — shared TOML and
  environment configuration-loading boundary and verification rules.
- [cli/AGENTS.md](cli/AGENTS.md) — Go backend, ConnectRPC, NATS/JetStream, authz, live events, backup/restore, and backend tests.
- [apps/frontend/AGENTS.md](apps/frontend/AGENTS.md) — SvelteKit frontend, Tailwind, i18n, browser verification, frontend tests, e2e, and Storybook.
- [proto/AGENTS.md](proto/AGENTS.md) — protobuf and generated public API reference guidance.
- [proto/chatto/api/v1/AGENTS.md](proto/chatto/api/v1/AGENTS.md) — public ConnectRPC API consistency rules for `chatto.api.v1`.
- [proto/chatto/admin/v1/AGENTS.md](proto/chatto/admin/v1/AGENTS.md) — administrative ConnectRPC API consistency rules for `chatto.admin.v1`.
- [proto/chatto/auth/v1/AGENTS.md](proto/chatto/auth/v1/AGENTS.md) — public authentication and capability-token API consistency rules.
- [proto/chatto/discovery/v1/AGENTS.md](proto/chatto/discovery/v1/AGENTS.md) — unauthenticated discovery and bootstrap API consistency rules.
- [proto/chatto/realtime/v1/AGENTS.md](proto/chatto/realtime/v1/AGENTS.md) — realtime WebSocket protobuf protocol rules for `chatto.realtime.v1`.
- [apps/desktop/AGENTS.md](apps/desktop/AGENTS.md) — desktop integration and native-helper testing guidance.
- [apps/docs-website/AGENTS.md](apps/docs-website/AGENTS.md) — public docs website guidance.
- [apps/whatto-chatto/AGENTS.md](apps/whatto-chatto/AGENTS.md) — Whatto Chatto, the public website that explains how Chatto works and shows the ADRs, FDRs, and glossary.
- `.agents/skills/**` — discoverable workflow skills. Skills prefixed
  `authling-` are Authling-specific; existing generic and `chatto-` skills are
  Chatto-specific unless their text explicitly says otherwise.
- `docs/fdr/INDEX.md` — Chatto feature behavior and rationale.
- `docs/adr/INDEX.md` — Chatto and explicitly repository-wide architecture
  decisions.
- `docs/architecture/INDEX.md` — the Chatto system map and the current
  runtime inventory, split by components, projections, NATS resources,
  subjects, runtime state, effects, and interfaces.
- `docs/GLOSSARY.md` — canonical Chatto terminology.

## Installed Skills

Treat skills listed in `skills-lock.json` as installed dependencies. Do not edit
their files directly. Make shared changes in the source repository and reinstall.
Put project-specific rules in repository-owned skills or `AGENTS.md`.

## Tooling

`mise` manages tools. Prefer its tasks when they are available.

Use an available browser tool suited to the task to inspect and verify Chatto
or Authling browser behavior. Playwright MCP and Chrome DevTools MCP are
examples. Do not use browser tools for general web research or public
documentation research. Use the available web or document research tools for
those tasks.

```sh
mise test
mise test-cli
mise test-events
mise test-natsruntime
mise test-datacrypto
mise test-appconfig
mise test-frontend
mise test-e2e
mise codegen
mise codegen-proto
(cd authling && mise test)
(cd authling && mise test-e2e)
(cd authling && mise build)
```

Run Authling's unprefixed tasks from `authling/`; its nested `mise.toml` owns
the Authling toolchain and workflow.

For an ad-hoc tool command, use `mise x -- ...`. Do not assume that `go`,
`pnpm`, `node`, or related binaries are on `PATH`.

The project mise environment appends `-trimpath` to `GOFLAGS`, including for
`mise x -- go test ...`. If a script replaces `GOFLAGS` after mise starts,
include `-trimpath`. Do not set project flags with the user-wide `go env -w`.

Turborepo runs the pnpm workspace tasks. Every workspace package must define a
`check` script that type-checks all of its source, tests, and examples, so
`mise check-workspace` (`pnpm run check`) checks the complete workspace. Turbo
caches `check` results and checks again only the packages that a change
affects. Use `pnpm turbo run check --filter=...<package>` for one package and
its dependents. The position of `...` is important: `--filter=<package>...`
selects the package and its dependencies, not its dependents. In a package
script, run Turbo with `pnpm -w turbo`, so the root script keeps local runs on
the local cache (ADR-102).

`mise codegen-proto` removes and generates again the TypeScript API files. Do
not run it at the same time as `mise test-cli`, a frontend build, or another
task that reads `packages/api-types`.

The workspace packages `@chatto/api-types`, `@chatto/translatto`, and
`@chatto/client` export their source (ADR-116). Load workspace imports through
a compiling tool, such as Vite, Vitest, tsx, or jiti. Plain Node cannot load
them. Translatto has a `build` script for npm releases. Its
published package exports compiled JavaScript and type declarations. The
client also has a publication build, which includes the private API types.

Put scratch files, such as PR bodies, commit messages, logs, and file backups,
in the gitignored `.context/` directory of the worktree. Do not use fixed paths
in `/tmp`. Parallel agent sessions share `/tmp` and can overwrite each other's
files. Use `mktemp` when a file must be outside the worktree.

When an agent needs a running Chatto server, launch `mise dev`. Launch
`mise dev-full` when the task also needs email, LiveKit, Authling, or the
Runling bot. mise runs each service in its own process group and stops all of
them when it gets a signal. Stop the stack before handing control back to the user.
Never leave a dev stack running in a detached or yielded terminal session.

## Chatto Documentation Updates

- Use FDRs for feature behavior/rationale and ADRs for cross-cutting decisions.
- Update the relevant file in `docs/architecture/` when you add, remove, or
  rename a server runtime component, EVT aggregate or subject pattern,
  runtime-state key family, durable effect, or HTTP route. The inventory does
  not copy a list that the code holds in one place, such as the EVT events,
  the NATS resources, the durable consumers, the registered projectors, or the
  mounted ConnectRPC services. It links to that code. An inventory entry is one row or
  one line: the name, a source link, and a short clause. Do not add prose to
  the inventory. Put behavior in an FDR, a
  decision in an ADR, and an invariant in a comment on the code that keeps
  it. The inventory records the server only. Do not add client runtimes,
  browser behavior, or development tools to it.
- Update `docs/GLOSSARY.md` when introducing, renaming, or clarifying canonical
  vocabulary.
- The public docs website serves self-hosted server operators first. Update
  `apps/docs-website/` when installation, configuration, security, monitoring,
  upgrades, troubleshooting, recovery, or a public integration contract changes
  for its readers. Member controls and feature walkthroughs belong in in-app
  help; until that help exists, keep feature behavior in the relevant FDR.
  Follow the human-authored page restrictions in `apps/docs-website/AGENTS.md`.
- Whatto Chatto (`apps/whatto-chatto/`) explains how Chatto works. When a
  change affects behavior that its overview or a deep-dive chapter describes,
  correct the page in the same pull request. When a review stamp test fails
  because a record changed, compare the page with the record before you stamp
  it. Use the `chatto-whatto-review` skill for both.
- Internal refactors, storage changes, implementation details, and added tests
  do not by themselves require public documentation updates. Record these in
  FDRs, ADRs, and architecture docs as applicable.
- Before editing public documentation, identify what the reader needs to learn
  or do differently. If there is no concrete answer, leave it unchanged. Keep
  justified updates limited to that difference; do not expand documentation
  merely because related code changed.
- Generated API reference updates must remain consistent with their source.
- Final release notes describe changes from the previous stable release to
  the final version. Do not document migrations between beta versions in the
  final release document. During a beta cycle, keep the API reference current
  without adding release-note entries for each intermediate API change.
- Keep `NOTICE` current when adding, removing, or materially changing bundled
  dependencies or shipped assets.

## License Metadata

- Chatto uses REUSE/SPDX license metadata. Keep `mise license-check` passing
  when adding files or changing license boundaries.
- Files are AGPL-3.0-or-later by default unless `REUSE.toml`, an SPDX header,
  or an adjacent `.license` file says otherwise.
- Runling under `packages/runling/` keeps its MIT license. `@chatto/client`
  under `packages/` uses Apache-2.0.
- Apache-2.0 applies to the independently versioned shared framework modules
  under `pkg/events/`, `pkg/jetstreamutil/`, `pkg/jobs/`, `pkg/natsruntime/`,
  `pkg/datacrypto/`, `pkg/ratelimit/`, and `pkg/appconfig/`, the framework-neutral
  `packages/translatto` runtime, plus explicit integration and documentation
  surfaces such as the standalone frontend source and image, public
  protocol/API definitions, generated TypeScript API clients, documentation,
  and examples.
- The Chatto server, CLI, and bundled server release artifacts should stay
  AGPL-3.0-or-later unless the license boundary is deliberately changed.

## Issues, Commits, And PRs

- When you mention a GitHub issue or PR in a chat reply, write a Markdown
  link, for example `[#123](https://github.com/chattocorp/chatto/issues/123)`.
  Use `/pull/` for PRs. The terminal does not make a bare `#123` into a link.
  In issue and PR bodies, a bare `#123` is sufficient. Milestone descriptions
  do not make `#123` into a link, so use full links there too.

- Releasable packages use Sweet Release. Add a note with
  `mise x -- sweet change <package-path>` for user-visible changes in each
  affected release unit. Chatto, its client, frontend, and desktop share the
  root note directory. See `CONTRIBUTING.md` and `docs/RELEASING.md`.
  If a change amends an existing unreleased note in the same release unit,
  you may update that note or combine the notes and remove duplicates. Describe the
  final behavior and preserve required upgrade actions and the release type
  needed for the combined change. Do not rewrite published release notes.

- Do not hard-wrap Markdown prose in Sweet Release notes. Keep each paragraph
  and each list item on one source line. Use line breaks only for Markdown
  structure, such as separate paragraphs, list items, headings, and code blocks.

- Use [chatto-code-review](.agents/skills/chatto-code-review/SKILL.md) for
  every review of a Chatto change, including self-review and branch and PR
  review.
- Every review that includes `apps/frontend/` must use
  [chatto-frontend-review](.agents/skills/chatto-frontend-review/SKILL.md).
  This includes self-review, branch and PR review, and architecture review.
- Use Conventional Commit format for commits and PR titles, for example `fix(api): ...` or `feat(frontend)!: ...`. Only mark breaking changes when they really are breaking.
- Always create pull requests as full, ready-for-review PRs. Create a draft PR only when the user explicitly asks for a draft.
- PR bodies should use clean Markup and summarize changes and link relevant FDRs, ADRs, glossary terms, and issues.
- If a PR closes an issue, include a GitHub closing keyword such as `Closes #123.` in the body.

- Use or update GitHub issues only when the user asks for issue or roadmap
  management, or when an explicitly invoked workflow requires it.
- When using `gh` for multiline PR/issue bodies, write Markdown to a file/stdin
  and use `--body-file`; do not pass escaped `\n` to `--body`.
- Do not rename the current branch unless explicitly asked.

## Chatto 部署 (cloudcone) — 绝对禁止本地编译

- **绝对禁止在本地编译 chatto 二进制再上传**。本地 `go build` 不带前端
  (`.client` 为空，无 `200.html`)，部署后 SPA 全部 500 ("Failed to load app")。
  2026-08-08 曾因此事故。
- **永远不要用本地 `go build`/`go vet`/`mise test-cli` 等来验证编译或跑测试**：
  本地构建产物不内嵌 bundled client (`clients/` 未编译进二进制)，编译通过 ≠
  可用产物；本地测试也不能代表 CI 环境。验证直接靠 GitHub Actions：
  改动完成后 push 到 `main`，看 `build-release` workflow 结果。
- 部署 chatto 的唯一正确来源：**GitHub Actions `build-release` workflow
  (push 到 `main` 分支触发) 的 rolling release**，产物内嵌前端。`build-release`
  自身含 `Test CLI` 步骤（`mise test-cli`），测试红则不发产物。
- 部署流程（2026-08-31 更新）：产物**只在 cloudcone 上**下载与替换，
  不再本机下载再上传。
  1. `git push origin main`（可含提交改动）触发 `build-release`（同时并行触发
     `ci.yml` 的完整测试矩阵）。
  2. `gh run watch <run-id> -R Hana-ame/chatto --exit-status` 等构建成功。
  3. **ssh 到 cloudcone，在 cloudcone 上直接下载并替换**（rolling release tag
     固定为 `ci/dev`，每次构建删除重建，永远指向最新）：
     ```sh
     ssh cloudcone
     cd /opt/chatto
     curl -fL -o /tmp/chatto_Linux_x86_64.tar.gz https://github.com/Hana-ame/chatto/releases/download/ci/dev/chatto_Linux_x86_64.tar.gz
     tar -xzf /tmp/chatto_Linux_x86_64.tar.gz -C /tmp chatto
     cp chatto chatto.pre$(date -u +%Y%m%dT%H%M%SZ)   # 先备份现役二进制
     systemctl stop chatto
     mv /tmp/chatto chatto.new && mv chatto.new chatto && chmod +x chatto
     systemctl start chatto
     ```
     为什么在服务器上而不是本机下载再上传（2026-08-31 部署实测踩坑）：本机访问
     GitHub 必须走 SOCKS 代理（`172.29.80.1:10808`），且本机到 cloudcone 的
     scp/SFTP 通道不稳定（两次挂起在 SFTP subsystem，直连 ssh 偶发 banner
     超时）；cloudcone 是公网 VPS，直连 GitHub 稳定。本机断连时可用
     `~/script/ssh/cloudcone.sh`（经代理）连服务器。产物核对：替换后
     `sha256sum /opt/chatto/chatto` 应与 build-release 产物一致。
  4. 验证：`curl 127.0.0.1:4000` 与 `curl -k https://chatto.moonchan.xyz/`
     均应 200，`journalctl -u chatto | grep -c 200.html` 为 0。
- cloudcone 上 chatto：`/opt/chatto/chatto`，配置 `/opt/chatto/chatto.toml`
  (`bind_address = '127.0.0.1'`)。入口：DNS `chatto.moonchan.xyz` → Cloudflare
  → cloudcone nginx:443 (`/etc/nginx/sites-available/chatto.conf`) →
  `proxy_pass http://127.0.0.1:4000`。**与 zen 8443 无关**。改配置先备份到
  `chatto.toml.bak.*`。

## 本地改动中文注释（硬性要求）

本仓库是 `Hana-ame/chatto` fork，在 upstream（`chattocorp/chatto`）之上有
一批本地独有改动（bind_address、fork 链接、build-linux
workflow 等）。本地改动的去向是本仓库的 `main` 分支，会持续与 upstream `main`
合并（2026-08-30 起；此前本地改动落在旁路分支 `ci/deploy`，该分支已随
merge commit ac7111fff 合入 `main` 并删除）。**所有本地改动必须就地加中文注释**，
写明当时的思路、目的、踩坑。
合并时注释会被保留；没有注释的本地代码一旦在冲突中被上游版本覆盖，
改动就无声无息地丢了。

### 如何读注释

- 代码里出现 `【本地改动 <短hash>】`（Go 注释、YAML/TOML `#`、Svelte
  `<!-- -->` 均可）＝该处是本 fork 独有，merge 上游时必须保留并重新审视。
- 没有该标记的代码默认是上游代码，不要误以为它是本地功能。
- 引用 hash 是引入该改动的本地 commit 短 hash（如 `32e1f566`、
  `218426d6`、`92d33bff`），可用 `git show <hash>` 回溯完整思路。
- merge 冲突时：本地标记的 hunk 冲突＝上游改了同一处，按语义决定保留
  本地行为还是跟上游，并在结果注释里写明取舍（如
  "merge upstream 时保留本地字段，同时跟随上游删除 …"）。

### 如何加注释

- 就地加在改动处附近（字段/函数/调用点旁），不另开文档。
- 格式跟随所在语言：Go 用 `//`，YAML/TOML 用 `#`，Svelte 用 `<!-- -->`。
- 以 `【本地改动 <短hash>】` 开头（hash 可后补，先写思路），
  后面接思路/目的/踩坑正文。
- 保持格式合法：Go 注释不要破坏 gofmt 缩进（struct 字段间的注释要
  tab 对齐），YAML 缩进不要破坏语法。
- 引用 commit hash 时用「发现/引入于 <日期>」辅助定位（如
  "2026-08-14 在合并 upstream main 后跑测试时发现"）。

### 写什么注释

注释必须包含（按重要性排序）：

1. **目的**：这段代码解决什么问题、在什么场景下触发。
2. **思路**：为什么这么设计（选这个方案而非别的）。
3. **踩坑**：踩过的坑、怎么发现的（测试/E2E/线上）、怎么修的、
   复现方式。这是最有价值的部分。
4. **边界**：影响范围（如"只影响 room 附件，头像/链接预览始终 WebP"）。
5. 测试函数必须标注「发现背景」：这个测试保护什么 bug、bug 怎么被发现、
   修复方式（对回归/防御性测试是硬性要求）。

### 必须加注释的场景

- 任何本地新增/修改的代码（Go、Svelte、YAML、TOML、测试）。
- 解决 merge 冲突后，给被保留的本地代码补注释说明取舍。
- 修改上游代码时：保留上游原有注释，把本地改动作为新增注释叠加，
  不要删上游注释（上游合并回来时会再次冲突）。
- 新增配置项、工作流、部署步骤时同样要写，不限于 Go 代码。

## 开工前先看 upstream main（硬性要求）

每次开始工作前，先同步并查看 upstream 的 main 有没有新提交：

```sh
git fetch upstream
git log --oneline HEAD..upstream/main
```

- 上游有新提交时，先评估本次任务是否会触碰相关区域；涉及或积压较多
  就**先合并再开工**，避免本地分支长期漂移导致后续合并冲突越滚越大。
- 把查看结果写进当次工作的最终报告（落后多少个提交、是否需要合并）。

## 合并 upstream 后的语义冲突审计（硬性要求）

每次从 upstream `main` 合并进本仓库 `main` 后、push/部署之前，必须做一次
**语义冲突审计**——git 报告零冲突 ≠ 安全：上游经常重命名符号、重构结构体、
改同文件的相邻区域，文本上不冲突但语义上可能已经打架。

### 审计步骤

1. **找交集文件**：upstream 本次动过的文件 ∩ 含 `【本地改动】` 标记的文件：

   ```sh
   git diff --name-only MERGE_SHA^1 MERGE_SHA > /tmp/upstream_files.txt
   grep -rl '本地改动' cli internal apps --include='*.go' -r | sort
   # 手工或脚本取两列表交集
   ```

2. **逐个核验交集文件的语义兼容性**，重点回答：
   - 上游是否重命名/删除了本地代码引用的符号？
     （例：2026-08-23 合并 #2087 把 `cookieCredentialFromSession`
     改名为 `cookieCredentialIDFromSession`，本地的 `/assets/*` 跳过
     Set-Cookie 逻辑依赖它的行为语义）
   - 上游的行为变更是否让本地改动失去意义或产生反效果？
     （例：上游删掉某条路径上的 cookie 下发，本地的对应 skip 是否还需要）
   - 上游重构的字段/函数与本地新增字段是否仍在同一处被初始化/消费？

3. **最小改动审计**：`git diff origin/main..HEAD --name-only` 应当只包含
   有明确用途的 fork 差异；出现来历不明的杂散文件要在报告里点名，
   由人决定去留（不要擅自删）。

4. 审计结果写进最终报告（表格：文件 × 上游改动 × 本地改动 × 判定）；
   发现有实际语义冲突的，修复时按「如何加注释」规则补记取舍。

### 已知的 fork / upstream 行为分歧（长期有效，每次合并必须逐条重审）

这些**不是** git 冲突，是行为策略上的分歧：上游有明确的做法，本 fork 故意不跟。
git 报零冲突 ≠ 这里没风险，每次合并都要逐条重审。

| 区域 | 上游做法 | fork 做法 | 记录位置 |
|---|---|---|---|
| 消息正文内联图片 | 定为禁用语法：`![alt](url)` 不出 `<img>`，安全默认 | 出 `<img>`，src 重写为 `https://proxy.moonchan.xyz/...` 代理取图，隐藏观看者 IP/Referer | `apps/frontend/src/lib/markdown.ts` 的 `proxyImageSource`；`MessageContent.svelte.spec.ts` 的 `renders images through the fork image proxy`；`.github/workflows/build-linux.yml` 的 Verify 步骤断言产物含 `proxy.moonchan.xyz` |
| 浏览器侧附件 URL | 携带 per-user 签名 ticket（`?access=`）：per-user、不可共享、不可 CDN 缓存；服务端校验签名用户仍是 asset 所在 room 成员，kick/leave 可撤销未来访问 | 走公开版 `/assets/files/{assetID}/{fn.ext}`（及 `/image/{w}x{h}/{fit}/{fn.ext}`）：无 ticket、无成员校验，assetID 即凭证，`public, max-age=31536000, immutable` | `cli/internal/core/attachments.go` 的【本地改动 2026-08-18】节（`GetPublicStable*`、`stableAttachmentPath`）；`cli/internal/http_server/assets.go` 的 `servePublicStableAttachment` / `servePublicStableTransformedAttachment`；`apps/frontend/e2e/authorized-asset-urls.test.ts`、`messages.test.ts` 的【本地改动 2026-08-30】 |
| 消息正文 LaTeX 公式 | 定为禁用语法：`$...$` / `$$...$$` 不出公式，安全默认（聊天产品不支持数学排版） | 出 KaTeX 渲染的公式（`<span class="katex">`）：`$...$` 行内 / `$$...$$` 独立行；懒加载 katex（JS + CSS），首屏 bundle 零开销；未启用 mhchem / html 插件，`throwOnError=false` 防恶意/畸形输入导致崩溃（恶意输入渲染为 TeX 错误框）；行内 `$...$` 要求内容含字母或 LaTeX 运算符才触发，避免聊天中 `$10` 等金额被误识别 | `apps/frontend/src/lib/markdown.ts` 的 `mathInline` / `replaceMathPlaceholders` 及【本地改动 2026-09-01】注释块；`MessageContent.svelte.spec.ts` 的 `math / LaTeX formula rendering` 测试块 |

- **2026-08-30 发现**：`build-release` 触发分支从 `ci/deploy` 改到 main 后，ci.yml 第一次
  在本仓库 main 上跑完整矩阵，`test-workspace` 的「does not render images as img tags」
  立刻红。fork 的 markdown.ts 此前只在 fork 自己的 workflow 里被编译，从未被 ci.yml 的
  单元测试覆盖，这个分歧潜伏了整个 fork 功能的生命周期。
- 上游把「图片禁用」视为安全不变量，fork 主动放宽它。若上游将来把这一点升级为安全修复，
  必须在此重新评估 fork 的取舍，不能默默跟随上游删除 fork 的图片能力。
- fork 侧现有防护：markdown-it 的 `validateLink` 拦 `javascript:`/`data:`/`file:`，
  `proxyImageSource` 再锁死 http(s)（其余降级为 `#`），img 加 `loading=lazy` +
  `referrerpolicy=no-referrer` + `rel=noopener`。附件、头像、链接预览不走这条路。
- **2026-09-01 安全审查：图片代理 302 透传风险已评估、决定接受**。攻击者可在消息里
  贴一个返回 `302` 的图片 URL：若 proxy 把 302（含 `Location`）原样透传给浏览器，浏览器
  会带着观看者真实 IP 直接请求重定向目标，绕过「隐藏观看者 IP」的核心承诺（前端
  `referrerpolicy=no-referrer` 只挡 Referer、挡不住 IP）；若 proxy 服务端跟随 302，
  可绕过对 `proxy_host` 的内网 IP 过滤（云元数据 `169.254.169.254` 等）。前端
  `apps/frontend` 无法从机制上防御（302 发生在代理与浏览器网络层），根治需在
  proxy 端（`proxy.moonchan.xyz`，不在本仓库）禁止 3xx 透传/对重定向目标二次校验。
  取舍：fork 已有「proxy_host 指向任意 host」的既有 SSRF 面（见 `markdown.ts`
  `proxyImageSource` 注释），302 只是加一层绕过；本次决定**接受该风险**，不引入
  前端加固，待 proxy 部署方处理。若上游收紧图片安全，必须在此重新评估。
- **2026-08-30 同日发现（附件 URL）**：同一轮 ci 里 `test-e2e (1/4)` 与 `test-e2e (2/4)` 各
  红 1 个用例，都是上游断言 URL 含 `access=` ticket、fork 实际返回无 query 的公开 URL：
  `authorized-asset-urls.test.ts:44`（Expected substring "access="）与
  `messages.test.ts:693`（Expected pattern `/\/image\/960x400\/contain\?/`）。另外 3 个 `✘`
  （jump-to-message / notification-policy / pagination）是 retry 后通过的 flaky，非真失败。
  上游自己 main 同时段持续绿，故确认是 fork 分歧而非上游回归。
- 附件 URL 这条的分歧比图片那条更重：它涉及访问控制与撤销语义（kick/leave 不再撤销未来
  访问），而不只是渲染。fork 在 `attachments.go` 里已明文接受该取舍，但每次合并都必须重审，
  尤其关注上游是否收紧了 `/assets/*` 的鉴权。

## Fork 与 Upstream 分歧概览（2026-01 快照）

本仓库是 `Hana-ame/chatto` fork，当前与 upstream (`chattocorp/chatto`) 的分歧状态：

- **上游领先**: 2 个提交
- **本地领先**: 85 个提交（从合并 ci/deploy 到 main 开始累积）
- **含本地改动标记的文件**: 60 个（Go 后端 28、前端源码 15、测试 10、工作流 4、文档配置 3）

完整分歧报告见 [`FORK-DIVERGENCE.md`](FORK-DIVERGENCE.md)，包含：
- 三大核心行为分歧详解（图片渲染、附件 URL、LaTeX 公式）
- 其他本地改动分类（bind_address、`core.assets.bypass_transform` 请求期 bypass、品牌链接、UI 布局、通知系统、CI/CD）
- 合并风险点评估（高/中/低风险区域）
- 维护建议

**硬性要求**：每次合并 upstream 后必须执行语义冲突审计，逐条重审三大核心分歧。详见上文「合并 upstream 后的语义冲突审计」节。

## Testing Judgment

- Pick the lowest test layer that exercises the change, but do not stop below
  the layer where the bug could occur.
- When testing an early rejection, use input that would fail a later check. The
  test should still return the early error.
- Choose additional integration or end-to-end coverage when the regression can
  occur only across component or process boundaries.
