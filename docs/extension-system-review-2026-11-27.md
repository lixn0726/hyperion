# Extension（插件）体系接入 Code Review

> 审查日期：2026-11-27 · 审查人：@coordinator（Botbowl DangoBowl playground）
> 范围：`extension.go` 接缝与注册表、`session.go` 装配、`loop.go` 接线、`compaction.go`（首个内建扩展）、`tool_exec.go` 分发、`sandbox.go` 关闭钩子；附带 `edit_tool.go` 与测试套件。
> 验证：`go build ./...` ✅ · `go vet ./...` ✅ · `go test ./...` 全绿 ✅ · `go test -race -run Extension` 全绿 ✅

---

## 总体结论

**接入质量整体较高**：seam 方向正确（canonical history 不可变 + outbound projection copy-on-write），Registry 并发语义严谨且有 race 压测，compaction 作为第一个内建 Extension 已在真实会话中端到端验证（`call_013` 服务端 cache hit **96.2%**，`m[0]` 在 soft pass 下逐字节零漂移）。

但存在一个**结构性未闭环**（extension 工具只广告、不执行）和若干一致性/耐久性问题。以下按严重度排列。

---

## P1 — 结构性缺口

### 1. Extension 工具「只广告、不执行」：协议边界断裂

**证据链**：
- `session.go` `assembleSession`：`sess.tools = append(BuiltInToolDefs(), reg.Tools()...)` —— 扩展贡献的 schema 会被发给模型；
- `tool_exec.go` `executeToolCall` switch 只认 `run_code` / `edit_file`，`Extension` 接口**没有 Execute 方法**；
- 模型一旦调用扩展工具，必然落入 `default` 分支，且错误消息 `"unknown tool %q; available tools: run_code, edit_file"` 还会误导模型（schema 里明明广告了这个工具）。

这已在 `docs/live-session-trace-swe-2-1-2026-11-27.md` 的模型自审中被独立发现过一次，迄今未修。

**建议二选一**（建议尽快决策，因为这是体系定义问题）：
- **方案 A（完整插件闭环）**：`Extension` 接口增加 `ExecuteTool(ctx, call model.Block) (model.Block, error)`，`executeToolCall` 增加 fallback 分发——按 registry 顺序询问各扩展认领工具名。需要同时解决：step 计数、trace 落盘、审批网关（扩展工具是否走 `RunAuthorizedTool`？）。
- **方案 B（YAGNI 收敛）**：明确声明当前 Extensions 是 hook-only（projection/telemetry），`Tools()` 仅为预留，**停止把 reg.Tools() 合并进 wire**，或至少在 Register 时拒绝非空 Tools() 并文档化。在真正出现第二个工具型扩展前，方案 B 更符合 ponytail 原则；但 `edit_file` 的接入路径（见 P4-4）暗示你们其实在往 A 走。

### 2. `applyBaselineFold` 先改内存状态、后持久化——失败路径状态不一致

**位置**：`compaction.go` `applyBaselineFold`。

```go
cm.coveredThroughSeq = ...   // 先 mutate
cm.m0Summary = summary       // 先 mutate
cm.m1Deltas = nil            // 先 mutate
...
if recErr := cm.recordCompaction(rec); recErr != nil && strictRecord {
    return CompactionResult{}, recErr   // 返回 error，但 cm 状态已变
}
```

- `Session.Compact`（strict=true）路径：调用方看到 error 会以为压缩未发生（也不 trim），但 **cm 内存里 m[0] 已生效**，下一次 `BeforeModelCall` 会用新基线投影——内存与 trace 持久化状态分叉，resume 后行为不可预期。
- auto pass 路径（strict=false）：record 失败被**完全静默**——摘要 tokens 已花掉（计入 usage），trace 里却没有 compaction 事件，审计链断裂；同时内存继续按已压缩运行。

**建议**：将 mutate 延后到 record 成功之后；auto 路径 record 失败至少应通过 `onCompacted` 或事件系统 surface 出来（哪怕不 fail turn）。

---

## P2 — 一致性/契约问题

### 3. Session 本体无并发保护，与 Registry 的并发语义不对称

`ExtensionRegistry` 有 `sync.RWMutex` + 12-goroutine race 压测，但 `Session` 本体没有任何重入守卫：并发 `RunTurn`、或 `RunTurn` 与 `Compact`/`SetModel` 并发会直接竞争 `s.messages`、`s.steps`、`cm` 内部字段。`streamStep` 里 `onCompacted` 的 swap/restore 模式在并发下必然错乱。

**建议**：最低成本是文档明确「Session is not goroutine-safe; one RunTurn at a time」+ `atomic.Bool` 重入守卫 fail-fast（比默默 corrupt 好）。这也被上一轮模型自审独立发现过。

### 4. 工具 schema 在 assemble 时冻结，与动态 Register/Unregister 语义矛盾

`s.tools` 只在 `assembleSession` 构建一次。Registry 提供了完整的动态注册/注销能力（测试还专门压测了并发 churn），但运行期注册的扩展工具**永远不会出现在 wire 上**；注销的扩展工具**永远留在 wire 上**。两个特性各做了一半，拼起来是矛盾契约。

**建议**：文档声明「extension tools 仅在构造时快照」（最简单），或真正动态重建（注意：tools 变化会破坏 prompt cache 前缀，`types.go` 注释自己强调了这点——所以快照其实是正确选择，应把动态 Register 的工具能力文档化禁用）。同时 `Register` 应检测与内建工具（`run_code`/`edit_file`）及其他扩展的工具名冲突。

---

## P3 — 较小问题

5. **`streamStep` 直接读写 `s.contextMgr.onCompacted` 私有字段**，绕过公共 `SetOnCompacted`——loop.go 与 compaction.go 产生私有耦合，Extension seam 的类型抽象被自己人打破。建议改用公共 setter（行为等价，接缝干净）。
6. **`AfterModelCall` 错误被静默丢弃**（`loop.go` `_ = s.extensions.AfterModelCall(...)`）：扩展的观测 hook 失败无任何痕迹。至少写入 trace 或 events。
7. **compaction 摘要调用不进 LLMCallSnapshot**：`requestSummary` 直接 `client.Stream`，绕过了 `streamStep` 的快照落盘。summarizer 是真实 LLM 调用且花费 tokens，trace 审计里完全不可见（仅 usage 数字并入）。建议记录为特殊 kind 的 LLM 调用事件。
8. **`WireMessages()` 双重深拷贝**：`streamStep` 已 `CloneSequencedMessages`，`renderProjectedMessages` 内部再 clone，`WireMessages` 又 clone 一次。热路径 O(N·blocks) 的三倍开销。拷贝防御本身是对的（不可变契约），但可以裁掉中间一层。
9. **`ExtensionRegistry.Tools()` 只 `maps.Clone` 浅拷贝 Parameters**：nested map（`properties`/`items`）仍共享底层引用，「防篡改」意图不彻底。鉴于 tool schema 本应只读，也可接受——但注释的意图与实现不符。
10. **`edit_file` 成为第二个 wire tool 与 README 宣言冲突**：README/设计日志的核心叙事是「模型仅面对一个静态 `run_code` 工具」，而 `BuiltInToolDefs()` 现在返回两个工具，`executeEditFileCall` 还是唯一走 `RunAuthorizedTool` 审批闭环的路径。这可能是**有意的架构演进**（审批门控的收益），但文档叙事没有同步更新，且它事实上充当了「插件工具该如何接入」的模板——强烈建议在决 P1-1 时以它为参照明确架构方向。

---

## 亮点（值得保留的设计）

- **seam 划分干净**：canonical history（`Session.messages` 带不可变 trace seq）与 per-step outbound projection 分离；`CloneSequencedMessages` 深拷贝防止扩展污染正史。
- **Registry 工程质量高**：insertion-order 快照保证 prompt cache 前缀稳定；Unregister 在锁外 Close（测试用 reentrant probe 验证）；LIFO Close + 幂等；12-goroutine 并发 churn race 压测通过。
- **compaction 实战证据强**：`m[0]` byte-identical replay、`PassSoftDelta` 顺风车归档指针（`[step output archived -> steps/*.out.txt]`）、`isUnsafeSplitAt` 保护 tool_call/tool_result 配对不被劈开、leading orphan tool_result 清理——全部在真实 trace 中验证。
- **fail-open 哲学正确**：summarizer 失败不毁用户 turn（return nil error 继续未压缩投影）。
- **`WithCloseHooks` 装饰器**：不动 Sandbox 核心接口，`sync.Once` 幂等，hook 在资源释放前执行——教科书式的生命周期扩展点。

---

## 建议行动顺序

1. **决策 P1-1**（extension 工具架构方向：A 完整闭环 vs B hook-only 收敛）——这是体系定义问题，其他都排在后面；
2. 修 P1-2（mutate/record 顺序）——真实正确性 bug；
3. P2-3 加 Session 重入守卫（一行 atomic + doc）；
4. P2-4 文档化工具快照语义 + 工具名冲突检测；
5. P3 随手清理。
