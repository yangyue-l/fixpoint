-- 给任务加上调用方标识，用于「按调用方的并发任务上限」。
--
-- 为什么要记在表里而不是放 Redis 计数：并发上限的语义是「同时有多少个任务没跑完」，
-- 这个事实本来就存在 status 字段里（pending/running）。从库里数最准，
-- 而且任务结束状态一变，计数自动就降下来了，不需要任何显式的加减操作——
-- Redis 计数器在 worker 被 kill 时会泄漏，得靠 TTL 兜底，反而更脆。

ALTER TABLE task
    ADD COLUMN api_key VARCHAR(64) NOT NULL DEFAULT '' COMMENT '提交方（密钥摘要前缀，不含明文）' AFTER model;

-- 计数查询是 (api_key, status) 的组合过滤，走这条索引
ALTER TABLE task
    ADD KEY idx_task_api_key_status (api_key, status);
