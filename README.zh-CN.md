# ControlHub

[English](README.md) | **简体中文**

**单二进制零信任 CMDB、6 引擎只读查询工作台、受控 SQL 变更与维护平台，以及 BYOA（自带本地 Agent）数据库排障控制面。**

ControlHub 以单个纯 Go 静态二进制（`CGO_ENABLED=0`）和非 root `FROM scratch` 容器镜像（`ghcr.io/fanduzi/controlhub`）交付，内置 Vite 8 + React 19 Console 前端资源（`go:embed`）、Go Console BFF 与 Goose SQL 迁移 — **生产环境零 Node.js 运行时依赖**。

## 闭环治理架构

```mermaid
flowchart LR
    OP["研发 / DBA / SRE（Console / CLI / 飞书钉钉企微）"] --> BFF["单二进制 Go 控制面 + 内嵌 SPA 与 BFF"]
    AI["本地 AI 助手（BYOA Bridge / 42 工具 MCP）"] --> BFF
    BFF --> VAULT["10 表 AES-256-GCM 凭证保险库 + 外部 KMS"]
    BFF --> WB["6 引擎受控工作台（SQL / 图表 / XLSX / 浏览器）"]
    BFF --> CHG["SQL 审核 + 3 秒预检 + 多级审批 + 集群互斥锁"]
    BFF --> DIAG["实时数据库诊断 + 告警自动取证 + 健康画像"]
    WB --> DB6["MySQL / TiDB / PostgreSQL / ClickHouse / Redis / MongoDB"]
    CHG --> RUNNER["原生在线 DDL / AIMD 归档 / Pull-Mode DDL Runner"]
    RUNNER --> DB6
    DIAG --> DB6
    DB6 --> OBS["零库抓取指标 + 不可变审计 + 合规证据包"]
    OBS --> OP
```

## 核心能力（`v1.25.0`）

| 能力域 | `v1.25.0` 开箱即用能力 |
| --- | --- |
| **零信任 6 引擎查询工作台** | 统一覆盖 **MySQL、TiDB、PostgreSQL（14–17）、ClickHouse、Redis、MongoDB**；提供只读 AST 守卫、Explain 执行计划、表结构自动补全、**纯 SVG 结果图表（`表格 \| 转置 \| 图表`：柱状/折线/面积/饼图，严格屏蔽脱敏列）**、面向 **MySQL / TiDB / PostgreSQL** 三类 SQL 引擎的**零外部依赖流式 `.xlsx`（Excel）+ CSV + NDJSON 审批数据导出**（内置公式注入中和、64 位大整数防精度截断、12 MiB 加密 ZIP 凭证封装、工作台内原地发起）、列级默认阻断与脱敏策略 + **15m–4h 临时明文查看授权**、多副本活跃查询监控与跨节点 Kill，以及 **Redis 前缀树浏览器（含批量 `TYPE`/`TTL`）**、**MongoDB 受控集合与脱敏索引浏览器**、**ClickHouse MergeTree 深层结构与活跃分区浏览器**。 |
| **数据字典、ER 图、结构比对与 PII 自动发现** | 全局数据字典检索（`GET /schema-catalog/search`）、团队业务注释/标签与个人收藏表；MySQL/TiDB/PostgreSQL 库级 ER 图（物理外键 + `*_id` 推断关系与 JOIN 片段）；跨环境 **Schema Diff**（GitHub 风格 DDL 快照与合并修复 `ALTER`）；融合业务注释的 **PII 敏感列自动发现**与一键收敛脱敏。 |
| **受控 SQL 变更、在线 DDL、归档与 GitOps 发布** | 可配置分环境 **23 条 SQL 审核规则** + 实时只读影响预检 + 3 秒并发变更预检（Pre-Flight）+ 多级审批流 + 维护窗口定时自动执行；**集群级维护互斥锁**（`db_cluster_maintenance_locks`）、受控 DML/原生在线 DDL（MySQL `INSTANT`/`INPLACE`、PG `CONCURRENTLY`、TiDB 原生 DDL）、**AIMD 自适应限流归档**（`throttled_archive`）、**`gh-ost` 残留影子表发现与清理**（`ghost_orphan_cleanup`），以及可选 Pull-Mode `controlhub-ddl-runner`（**`gh-ost`**、**`binlogviz flashback`**、**`pg_repack`**）与多阶段金丝雀 **SQL Rollout 流水线**。 |
| **实时数据库诊断、告警自动取证与写风暴归因** | 独立最小权限只读诊断通道（MySQL/TiDB/PostgreSQL 会话、锁等待、主从复制、可选 BinlogServer/TiCDC、带生产 Step-Up TOTP 的受控会话终止）；**告警自动取证黑匣子**（9 规则确定性 RCA + 90 秒风暴冷却）；**跨引擎表级负载与 AST 写风暴归因**（精准区分写入目标表与只读关联表）；**跨引擎数据库健康画像与单表全生命周期时间线**；Top SQL 慢查询与索引变更草稿；**PostgreSQL 维护顾问**（膨胀率、Autovacuum、冗余/缺失索引、MultiXact 回卷、空闲事务深度）及每日健康日报。 |
| **企业认证、零信任治理与 SRE 运维闭环** | Argon2id + RFC 6238 TOTP MFA（8 组恢复码、生产强制 MFA 策略）、OIDC/SSO（PKCE + JWKS + 组角色/团队映射）、Teams 作用域 RBAC、**10 表 AES-256-GCM 凭证库与外部信封 KMS**（Vault Transit / AWS KMS / HTTP KMS）、SOC2/ISO27001 合规态势与签名证据包、飞书/钉钉/企业微信/Slack **交互式审批卡片**、内置 HA 调度器、TLS 证书扫描与到期雷达、内部状态页、值班排班/升级策略、事件响应、变更冻结窗与标准作业 Runbook。 |
| **CMDB、自动发现与 BYOA 42 工具 MCP** | 8 类强类型 CI 资产与拓扑/爆炸半径图谱；内建 K8s / 多云（AWS/阿里云/腾讯云）/ 主机只读采集器；**42 工具只读/草稿型 `controlhub-mcp`** 与仅监听回环地址的 **`controlhub-agent-bridge` 2.1**（零服务端大模型密钥、零数据库密码泄露给模型）。 |

## 开源方案客观对比

| 维度 | ControlHub（`v1.25.0`） | Bytebase | Archery | Yearning |
| --- | --- | --- | --- | --- |
| **开源协议** | Apache-2.0 | MIT（开源版）/ 商业企业版 | Apache-2.0 | AGPL-3.0 / 商业版 |
| **部署形态与依赖** | 单个纯 Go 静态二进制（`FROM scratch`，内嵌前端与 BFF，仅需 MySQL 8 元数据库） | Go 二进制 + Postgres 元数据（开源版 + 商业企业版） | Python/Django + Redis + Celery + MySQL + goInception | Go 二进制 + MySQL（社区版 + 商业版） |
| **只读工作台与多引擎** | 6 引擎（**MySQL / TiDB / PostgreSQL / ClickHouse / Redis / MongoDB**），内置 SVG 图表、面向 **MySQL / TiDB / PostgreSQL** 的 `.xlsx`/CSV/NDJSON 审批导出、Redis 树与 `TYPE`/`TTL`、Mongo 索引、CH 分区浏览器 | SQL 引擎覆盖最广（含 Oracle / SQL Server / Snowflake 等），内置 SQL Editor 与脱敏 | 引擎插件丰富（含 Oracle / MSSQL / Redis / MongoDB / ClickHouse 等） | 以 MySQL SQL 审核与查询为核心 |
| **列级脱敏与临时提权** | 默认阻断（Fail-Closed）披露策略、列血缘追踪、PII 自动发现、`15m–4h` 临时明文查看审批 | 支持数据脱敏与权限管控（高级合规/脱敏特性主要位于商业版） | 支持脱敏插件与查询权限管控 | 基础敏感字段脱敏 |
| **DDL/DML 变更执行** | 23 条规则 + 3 秒预检 + 多级审批 + 集群互斥锁 + 原生在线 DDL / AIMD 归档 + 可选 `gh-ost`/`binlogviz`/`pg_repack` Pull-Runner + GitOps 灰度流水线 | GitOps CI/CD 与 200+ 审核规则非常成熟，支持批量发布与在线 DDL（企业级规则/SSO/KMS 偏向商业版） | 基于 goInception / gh-ost / pt-osc 的审批与执行工作流 | 轻量级 MySQL 内置 Go 审核与执行 |
| **实时诊断与运维闭环** | 原生打通 CMDB 拓扑、多引擎诊断、告警自动取证 RCA、AST 写风暴归因、PG 维护顾问、健康画像、值班/事件/Runbook/状态页 | 专注数据库 DevSecOps 与 Schema CI/CD（需外接监控与事件平台） | 基础慢日志/实例监控接入，不含 CMDB/事件/值班闭环 | 专注 SQL 审核与查询，不含诊断与事件运维闭环 |
| **AI / MCP 安全模型** | 服务端零模型密钥；回环 **BYOA Agent Bridge** + **42 工具受控 MCP**，个人配额与最小权限隔离 | 内置 SQL Copilot / AI 辅助功能 | 社区扩展为主 | 有限的第三方模型对接 |
| **客观取舍** | 暂不覆盖 Oracle/SQL Server/Snowflake；生态较新；非关系型引擎聚焦受控只读检视而非写入变更 | SQL 引擎广度与 GitOps 生态领先，但部分企业级治理/SSO/KMS 需商业授权 | 老牌引擎覆盖全面，但 Python/Celery 组件运维较重、现代零信任治理较弱 | MySQL 场景轻巧易上手，但跨引擎与 SRE 诊断能力有限 |

## 界面导览

以下实拍图均截取自 `v1.25.0` 实时 6 引擎本地体验环境（`1440×900`）：

| 双工作区切换与数据库资产大盘 | 查询工作台纯 SVG 图表与防遮挡 AI 浮标 |
| --- | --- |
| ![双工作区切换与数据库资产大盘](docs/screenshots/workspace-studio.png) | ![查询工作台纯 SVG 图表](docs/screenshots/workbench-chart-xlsx.png) |
| 一键切换「数据库」与「运维 SRE」工作区，集中呈现六大引擎状态与综合健康评分。 | 零第三方依赖内联纯 SVG 柱状/折线/面积/饼图，严格剔除脱敏列并自动避让底部分页栏。 |

| 工作台内受控 `.xlsx` 导出弹窗 | 跨库 Schema Diff 结构比对 |
| --- | --- |
| ![工作台内受控 XLSX 导出弹窗](docs/screenshots/workbench-export-xlsx.png) | ![跨库 Schema Diff 结构比对](docs/screenshots/schema-diff.png) |
| 在当前工作表内直接提交 Excel（`.xlsx` 冻结表头/自动筛选/防公式注入）/ CSV / NDJSON 导出审批单，保留现场 SQL 与结果上下文。 | 零业务行读取的跨库结构漂移比对，展示逐行 DDL 差异、Diff SHA-256 与单表生命周期联动。 |

| SQL 变更 3 秒安全预检与影响评估 | 数据库 5 维健康画像与容量预测 |
| --- | --- |
| ![SQL 变更 3 秒安全预检](docs/screenshots/change-preflight.png) | ![数据库 5 维健康画像](docs/screenshots/db-diagnostics-health.png) |
| 并行执行 6 项上线前体检（SQL 审核、维护窗、活跃事件、健康分、集群互斥锁、爆炸半径）与不可变预检留痕。 | 0–100 五维健康评分、检查项可用性矩阵、容量剩余天数预测与 24 小时读写负载潮汐分布。 |

## 5 分钟本地体验（6 引擎 Playground）

想在本地一键启动 **MySQL 8.0（含飘移对比库）、PostgreSQL 16（含 ~48% 膨胀演示数据）、TiDB 8.5、Redis 8 TLS、MongoDB 8 TLS、ClickHouse 26 TLS** 完整演示环境？（**仅限本地评估，切勿用于生产**）：

```bash
cd deploy/demo
./seed.sh
# 浏览器打开 http://localhost:18780
# 管理员: admin@company.local / DemoAdmin!2026
# 开发者: dev@company.local   / DemoDev!2026
```

更多说明见 [deploy/demo/README.md](deploy/demo/README.md)。

## 生产部署方式

### 方式一：零 K8s 生产 Docker Compose 套件（推荐）

参见 [deploy/compose/README.md](deploy/compose/README.md)，内置非 root 只读容器、Caddy 自动 HTTPS 及可选 `--profile observability`（Prometheus + Alertmanager + 39 面板 Grafana）：

```bash
cd deploy/compose
docker run --rm -u "$(id -u):$(id -g)" -v "$(pwd):/out" \
  ghcr.io/fanduzi/controlhub:v1.25.0 \
  init --mode compose --out /out --console-origin https://controlhub.example.com

docker compose up -d
BOOTSTRAP_ADMIN_EMAIL="admin@example.com" \
BOOTSTRAP_ADMIN_PASSWORD="<strong-password>" \
  docker compose run --rm --no-deps \
    -e BOOTSTRAP_ADMIN_EMAIL -e BOOTSTRAP_ADMIN_PASSWORD \
    controlhub bootstrap-admin

docker compose exec controlhub /controlhub doctor --json
```

### 方式二：Kubernetes OCI Helm Chart

```bash
helm upgrade --install controlhub oci://ghcr.io/fanduzi/charts/controlhub \
  --version 1.25.0 \
  --namespace controlhub --create-namespace \
  --set existingSecret=controlhub-secrets \
  --set env.CONTROLHUB_BFF_CONSOLE_ORIGIN=https://controlhub.example.com
```

### 方式三：Linux 单二进制与 `systemd`

参见 [deploy/systemd/README.md](deploy/systemd/README.md)、[企业 Day-1 上线手册](docs/company-onboarding.md)、[生产部署指南](docs/deployment-production.md) 与 [平滑升级与故障恢复手册](docs/upgrading.md)。

## 开发与验证

```bash
# 单元测试与代码检查
make test
go vet ./...
make openapi-validate

# Goose SQL 迁移审计（DeltaScope v1.2.0+）
make migrate-audit GIT_DIFF=HEAD

# Docker 集成测试与 OpenAPI 模糊测试（不触碰本地日常库）
make test-integration
make test-openapi-fuzz
```

完整开发指南、模块地图与 API 列表请参阅英文主文档 [README.md](README.md)。
