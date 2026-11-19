# mini-crdb

基于 CockroachDB 代码与设计的单机版 mini-cockroach（学习导向）：自研最小化 LSM（mini-LSM）+ MVCC 单机 KV，之上自研 SQL 层（行式火山 + 向量化双执行引擎），最终编译为单一二进制。

## 文档

- [架构设计文档](docs/architecture.md)：分层架构、自研 mini-LSM 设计、CockroachDB 代码复用策略、向量化执行设计
- [功能拆解 / 任务分解 / 排期](docs/roadmap.md)：里程碑、WBS、18 周排期与验收标准
- [设计评审与处理记录](docs/review-2026-11-18.md)

## 里程碑速览

| 里程碑 | 目标 | 预计 |
|---|---|---|
| M1 | mini-LSM + MVCC + 事务（Step A） | 2027-01-01 |
| M2 | SQL CRUD（REPL 跑通） | 2027-01-29 |
| M3 | 二级索引 / 聚合 / 显式事务 | 2027-03-05 |
| M4 | 事务 Step B（intent 模型）+ GC + 向量化引擎 + v0.1.0 发布 | 2027-04-23 |
