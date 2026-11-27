-- 给任务加上类型，把「只验证」也变成一种异步任务。
--
-- 为什么要落库而不是放队列消息里：任务类型决定了执行动作，而 worker 可能
-- 因为重投、重启拿到一条字段不全的旧消息。库里那份记录才是权威，
-- 队列消息只是「有个任务该跑了」的提醒。
--
-- 默认值 'fix'：加列之前写的行全是修复任务，加上之后不必回填。

ALTER TABLE task
    ADD COLUMN kind VARCHAR(16) NOT NULL DEFAULT 'fix' COMMENT '任务类型：fix=修 bug / verify=只验证' AFTER problem;
