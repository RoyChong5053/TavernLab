# TavernLab · Plan

> 最后更新：2026-11-17
> 状态：**设计定案，待实施**（本轮只做规划与仓库整理，未改动任何 Go 代码）
> 配套计划：`rag-mcp-server/plan.md`（工具面精简与通用 record 层）

---

## 0. 背景与本轮讨论

### 0.1 起因

评估了「是否 fork OpenCode」以及「能否把 OpenCode 的能力搬进 TavernLab」。结论是**都不做**：

- OpenCode 已从一个轻 TUI 演化为完整 AI 编程平台（Effect-TS + 37 个 package + Electron 桌面端）。它的重量主要来自 **Electron（Chromium）** 和 **Effect-TS 的类型/运行时复杂度**，而非 TUI 本身。fork 它等于继承整套复杂度 + 与高速上游（commit 已 6 万+）的合并债。
- OpenCode 的精华（文件系统、shell/pty、工具编排、VCS）服务于「编程」；TavernLab 服务于「角色陪伴」。**领域分叉点正是价值所在**，硬搬是负收益。

### 0.2 TavernLab 的真实优势（本轮确认）

1. **角色个性鲜明**：角色卡 / profile / 模块化的 system prompt。
2. **上下文预算引擎**：`L1 locked / L2 trim / L3 elastic` + `evict_priority` + floor，逐级淘汰，`internal/engine` 设计干净且源无关（`Item` / `ItemList` 可插新来源）。
3. **自动 RAG**：`resolveMCP()` 每轮用 `lastUserText` 无条件检索，模型无感知——这是**预检索注入**，比「让模型自己决定调什么」在陪伴场景更稳、更沉浸。
4. **Audit 即核心**：每次生成落 `data/audit/<id>.json`，支持 Replay / Edit&Replay。

### 0.3 指导原则

> **不 fork OpenCode。抄它的教训，不抄它的复杂度。**
> 尤其抄这一条：*每一步是一次显式的 LLM 调用，从持久化历史继续；不要做内存里的工具循环。*

---

## 1. 决策摘要（本轮定案）

| # | 决策 |
|---|---|
| D1 | 不 fork OpenCode；TavernLab 自身演进。 |
| D2 | 新增 **agent 模式**，与 **chat 模式**并存；**chat 模式保持字节级不变**（零回归）。 |
| D3 | 自动 RAG **永远隐形预注入**，不暴露为「模型可选工具」；agent 模式只在其上**叠加**可选的可执行工具。 |
| D4 | **prompt-skill（人设/知识/输出格式/检索路由）** 与 **executable-tool（真执行：查行情、算数、读文件）** 严格分开。前者走模块预设，后者走 MCP 工具循环。 |
| D5 | 工具结果**持久化后重跑 assemble + 预算**，不做内存 tool loop。 |
| D6 | 财务/记账走**独立记账 app + MCP 胶水层**；数据用**追加式事件日志**当数据库；RAG 只做记忆/召回，**不做聚合**。 |
| D7 | rag-mcp-server 增加**通用的结构化记录层**（仅 2 个新工具），并收敛现有工具面（详见其 plan.md）。 |
| D8 | 重构 `main.go`（3639 行）为薄 glue，业务逻辑下沉到 `internal/`。 |

---

## 2. 运行模式：chat vs agent

### 2.1 chat 模式（现状，不变）

```
载入历史 → chatToTurns → loadModules → renderModules
→ resolveMCP(自动检索) → engine.Assemble(预算/淘汰)
→ buildUpMessages → proxy.Forward/Stream(单次上游调用) → saveReply → maybeDistill
```

### 2.2 agent 模式（新增）

在 `/api/chat` 增加 `mode: "agent"` 字段（默认 `chat`）。agent 模式下：

```
Assemble → 带 tools 发请求
→ 解析 tool_calls
→ 执行工具(经 MCP)
→ 把 tool 结果【持久化】
→ 重新 Assemble(过预算)
→ 再发 → …（有界循环 3–5 步）
→ 最终回复
```

**硬性约束：**

1. **有界循环**：最大步数 3–5，防死循环烧钱。
2. **每步一次显式调用**：从持久化历史继续，不维护内存里的累积 tool loop。
3. **自动 RAG 不变成工具**：仍由 `resolveMCP()` 预注入；agent 只额外拿到「可执行工具」。
4. **模型能力门禁**：上游模型须支持 OpenAI 风格 `tools/tool_calls`；不支持则优雅降级回 chat 模式。
5. **角色不破功**：需要一层「工具使用内部化、对外仍以角色口吻回复」的 prompt 包装；工具调用细节不应出现在对用户的叙述里。
6. **audit 扩展为多步**：一条记录 + 每个 step 的 tool_calls/results，保持 Replay 可用。

### 2.3 模式开关

- 请求级：`mode`
- 角色级默认值：角色 profile 可设默认模式
- UI：composer 上一个开关（plan/chat ↔ agent）

---

## 3. 上下文预算引擎 × 工具结果

现有 `engine` 的 `Item` / `ItemList` 天然支持把**工具结果当一个 L2/L3 列表**：

- 每个工具结果 = 一个 `Item`，带 `EvictRank`（越旧/越不相关先淘汰）。
- **当前步依赖的工具结果不可被淘汰**：用 `floor` / `protected` 保护本轮活跃依赖；只有「上一轮的旧结果」才可被挤出。
- 体积巨大的原始输出 → 放 L3 elastic（空间不够整体丢弃）。
- 这正是 TavernLab 相对 coding agent 的结构性优势：**工具输出不会撑爆上下文**。

---

## 4. 记忆与蒸馏（Memory / Distilled logs）

### 4.1 现状

- `internal/distill` 产出日记行（`distill.Entries`），`distillItems()` 每轮同步读取喂给 context（作为 L2 `distilled_log`）。
- 同时又会经 `store_memory` 向量化进 collection → **本地文件与向量副本两份真相**（脑裂）。

### 4.2 定案

- 蒸馏日记本质是「带 provenance 的结构化流」，复用 rag-mcp-server 的**通用 record 层**（见其 plan.md）。
- **单一真相**二选一：
  - 推荐：**MCP 权威 + TavernLab 本地写穿缓存**（手机/网页/agent 看到同一份日记）；
  - 或：本地权威 + 异步推 MCP。
  - 不允许两边都是权威。
- **热路径护栏**：`distillItems → 喂 context` 这一同步读**不能**变成每轮一次 MCP 往返。保留本地镜像/缓存，异步同步；MCP 不可用时 fail-open，绝不因日记取不到而报错。

---

## 5. 财务 / 记账（独立 app + MCP 胶水）

### 5.1 为什么不是「用 RAG 取代数据库 / 记账 app」

- `search_memory` 是 top-k 排序，**不是**穷举；`search_document` 是 ripgrep 过滤扫描，返回**匹配行**而非聚合。
- **检索 ≠ 聚合**。「这个月花了多少」需要 `SUM/GROUP BY/日期过滤`，让 LLM 对几百行做算术 = 会错、会爆预算，**金额零容忍**。
- 正确定位：**RAG 只做记忆/召回**（「那家很贵的日料是什么」），聚合交给**确定性代码**。

### 5.2 分层

```
 手动录入 / 拍照收据
        │
        ▼
┌───────────────────────────────────┐
│ 记账 App (Go core + 静态 web UI)   │
│  OCR → 草稿 → 人工确认             │
│  提醒 / 预算 / 图表                │
│  MCP server（唯一写者）            │
└───────────────┬───────────────────┘
    append-only │
         ledger.jsonl + snapshot.jsonl
                │
  MCP: record_write / record_query / (optional) search_memory
                │
     ┌──────────┴───────────┐
     ▼                      ▼
 TavernLab 理财角色(agent)   App UI / 报表
 - record_query → 精确数字    - 图表 / 花式提醒
 - search_memory → 语义回忆
 - 叙述，不做算术
     │ 仅月度摘要
     ▼
 money_general (向量, 可选)
```

### 5.3 数据模型：追加式事件日志（append-only ledger）

> **真相 = 只追加、永不改写的日志；任何查询引擎都只是可重建的投影。**

**9 条硬规则：**

1. 一行一个不可变事件，只追加：`txn.created` / `txn.updated`(全量快照) / `txn.deleted`(墓碑)。
2. **金额用整数最小单位 + 币种**：`amount_minor: 3850`、`currency: "CNY"`。**永远不用 float 存钱**。
3. **两个时间戳**：`occurred_at`(消费时间) vs `created_at`(录入时间) —— 修掉「归档日 ≠ 交易日期」的坑。
4. 每条带 `v`(schema 版本)；迁移 = 读取时 fold 升级旧事件，不改老文件。
5. **稳定 ID（ULID）**：收据/OCR/app/agent 引用同一 id。
6. **类目/账户是独立参照记录**（也追加式），不用自由字符串漂移。
7. 定期写 `ledger.snapshot.jsonl`（folded 状态），读 = 快照 + 尾部事件。
8. **单写者纪律**：记账 app 的 MCP server 独占文件；UI 与 TavernLab agent 都只经 MCP 工具写，谁都不直接碰文件（追加 + flock + fsync）。
9. 随时导出 CSV / JSONL / Beancount（纯文本 future-proof 归档）。

事件样例：
```jsonl
{"v":1,"id":"01J8X...","type":"txn.created","ts":"2026-11-03T12:30:00+08:00","data":{"occurred_at":"2026-11-03T12:20:00+08:00","direction":"out","amount_minor":3850,"currency":"CNY","category":"餐饮","merchant":"星巴克","note":"和同事","account":"招商信用卡","receipt":null}}
```

### 5.4 何时升级到 SQLite

满足任一条件再换，用**纯 Go 的 `modernc.org/sqlite`**（无 cgo、无原生模块、单文件可 rclone）：
- 无法串行化的多写者；
- 数据到几万+ 且要复杂 ad-hoc 查询/实时看板；
- 需要跨实体强一致/外键。

因为已有**追加式事件日志**，迁移只是「把日志重放进 SQLite」——零风险。个人记账量（10 年也就几万条，Go 内存 fold 毫秒级）JSONL 足够。

### 5.5 OCR 批量录入（护栏）

1. 拍照 → OCR（本地 PaddleOCR/Tesseract，或 one-api 视觉模型）→ 生成**草稿**。
2. **人工确认页**逐条核对 → 改错 → 提交。
3. 走一个 `bulk` 写工具（一次调用多笔，省 token/往返）。
4. **绝不让 OCR 直接落账**（金额识别错是常态）。

### 5.6 查询示例：「今年薯片花了多少」

- 确定性：`record_query(collection="money", aggregate={sum:"amount_minor","group_by":["category"]}, where={direction:"out", text_match:"薯片"}, from=2026-01-01, to=2026-12-31)`。
- 真语义（「那种膨化零食」）：先 `search_memory` 召回候选，再按 id 精确 `record_query` 子集。
- 角色只负责把问题翻译成参数 + 叙述。**算术永远在 Go 里。**

---

## 6. 与 rag-mcp-server 的接口（详见其 plan.md）

- 新增通用 **`record_write`** / **`record_query`** 两个工具（不叫 money，服务任意结构化流）。
- schema 用声明式配置，写入时做类型校验（钱 = int）。
- 工具面收敛 + `toolset` 分层：agent 侧只看到高频工具，admin/CLI 另开。
- TavernLab agent 模式只勾选高频工具集。

---

## 7. `main.go` 重构

- 现状：`main.go` **3639 行 / ~130KB**，web glue、distill、图片处理、MCP、reitti 轨迹全糊在一起。
- `internal/` 是干净资产（engine/store/distill/reitti/vectorize/mcp…），**不动**。
- 目标：把 web 层 glue 与业务编排从 `main.go` 抽出，下沉到 `internal/` 对应模块；`main.go` 只保留路由注册与装配。
- 与 agent 模式/记账无关，但属于同一轮「降低复杂度」的工程整理。

---

## 8. 分阶段

### P0 — 模式开关与文档
- `/api/chat` 增加 `mode`（默认 chat，行为不变）；UI 开关；角色级默认值。
- 完成本 plan.md 与 rag-mcp-server/plan.md。

### P1 — 工具循环骨架（仅 MCP 工具）
- agent 模式：带 `tools` 发请求 → 解析 `tool_calls` → 执行 → **持久化** → 重新 Assemble → 再发。
- 有界 3–5 步；模型能力门禁 + 降级。
- 工具来源：复用 `mcp.CallTool`（通用），先接 rag-mcp-server 的高频工具集。

### P2 — 工具结果进预算 + audit 多步
- 工具结果作为 L2 `Item`（`EvictRank`），当前步依赖设 floor。
- audit 扩为多步链（step / tool_calls / results）。

### P3 — 角色化工具与护栏
- 按角色配置工具白名单；保人设 prompt 包装（工具使用内部化）。
- fail-open、超时、错误上报。

### P4 — 记账 app + record 层落地
- rag-mcp-server 的 `record_*` 工具与 toolset 分层就绪后，落地记账 app（OCR → 确认 → bulk 写）与 `money` collection。
- 蒸馏日记迁到 record 层（写穿缓存）。

### P5 — `main.go` 拆分
- 抽出 web glue / 编排，保持 `internal/` 不动。

---

## 9. 风险与护栏

| 风险 | 护栏 |
|---|---|
| 角色破功（模型说「我要调用工具」） | prompt 包装 + 对外只输出角色口吻 |
| 工具死循环 / 烧钱 | 有界步数 + 超时 |
| 上下文被工具输出撑爆 | 工具结果走预算引擎，L2/L3 + floor |
| 上游模型不支持 tools | 能力探测 + 降级 chat |
| MCP 故障影响聊天 | 全程 fail-open，主链路不依赖 MCP |
| 两份真相（本地日记 vs 向量副本） | 单一真相 + 写穿缓存 |
| MCP 变 god-service | record 层做成干净兄弟包，业务规则留 app |
| 金额算错 | 整数最小单位 + 确定性聚合，LLM 不算术 |

---

## 附录 A：历史计划存档 — Reitti 地理增强蒸馏（摘自旧 `PLAN.md`）

> 原文最后更新 2026-09-30，状态「待实施」。保留要点以免丢失。

**目标**：每次蒸馏时，除聊天记录再抓一段最近 Reitti 移动数据（经 reitti-mcp 解析），让 LLM 把「我在哪/在做什么」与「我说了什么」关联，产出地理更厚的 `distilled.md`，并把事件向量化进独立 collection 供 8 回合一次的浮动召回。

**设计原则**：
1. 两条地理线互补且独立开关：GT20 `gps-logger` → `time_anchor.{{location}}`（保底）；Mate10+Colota → Reitti → reitti-mcp（实验线）。
2. 窗口由调用方给（默认「距上次蒸馏」），MCP 侧 `max_hours` 兜底。
3. 合并进现有那一次 distill LLM 调用，不新增第二次。
4. `[USER STATE]` 卡片粒度做成 setting（`diary_store_state`，默认关）。

**分期**：P1 注入 `[Recent Movement]` + 提示词改写（移动数据是证据/背景，禁止写成独立 LOG 行，冲突以用户自述为准）；P2 日记卡片向量化（`internal/mcp` 加 `Store()`，去重记 `logOrder`）；P3 浮动召回 `diary_rag` block（按 collection 分流、query=最近 3 条 user 消息、挂 `runDistill` 的 8-turn 节拍写 `diary_recall.json`，聊天只读缓存）；P4 真机验证。

**已知风险**：Reitti 公共 API 无 trips/交通方式；数据少窗口常空须 fail-open；时区已在 MCP 侧锁死别再引入第二次；`listInputs()` 改动要带回归；隐私（高精度轨迹会被向量化长期留存）。

---

## 附录 B：仓库整理记录（2026-11-17）

- 将 7 个散落的 `DEVLOG_*.md` 归档进 rag-mcp-server 的 **`global_memory`** collection（经 `store_memory`，metadata 标注 `source_file / project=TavernLab / kind=devlog`），随后从仓库删除：
  - `DEVLOG_2026-09-22.md`、`DEVLOG_2026-09-23.md`、`DEVLOG_2026-09-24.md`、`DEVLOG_2026-09-27.md`、`DEVLOG_2026-10-13.md`、`DEVLOG_2026-10-13-v2.md`、`DEVLOG_2026-10-27.md`
  - 归档后 `global_memory` chunk 数：17640 → 17730（+90）。
- 旧的 `PLAN.md`（Reitti 计划）内容并入本文件附录 A 后删除。
- 仓库根目录文档收敛为：**`plan.md` + `README.md`**（子项目的 README 保留）。
- 说明：rag-mcp-server 在另一台主机（`192.168.10.2:8199`），无法读取本机路径，故归档通过 `store_memory`（文本经 MCP 传输）完成，而非服务端 `documents_import`。
