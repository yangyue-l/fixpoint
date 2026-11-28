-- 给任务加上「验收强度」与「成本」两组列。
--
-- 为什么这两组要落库而不是只放日志里：
--   1. 成功率是个会骗人的指标。一个仓库没有测试时，只要编译过就算成功，
--      这种「成功」和跑完两百条断言才通过的成功，价值完全不同。
--      不把用例数存下来，事后没有任何办法把它们区分开。
--   2. 「修一次多少钱」是这类系统绕不开的问题。只在日志里打 token 数，
--      就没法按调用方、按时间段聚合成本。
--
-- 全部 NOT NULL DEFAULT 0：加列不必回填，历史行表示「当时没有采集」。
-- 也正因为默认 0，报告里 0 一律解释为「未知或没有」，不要当成真实的零。

ALTER TABLE task
    ADD COLUMN tests_run         INT    NOT NULL DEFAULT 0 COMMENT '实际执行的测试用例数，0=仓库无测试' AFTER steps,
    ADD COLUMN changed_files     INT    NOT NULL DEFAULT 0 COMMENT '补丁涉及的文件数' AFTER tests_run,
    ADD COLUMN changed_lines     INT    NOT NULL DEFAULT 0 COMMENT '补丁增删行数之和' AFTER changed_files,
    ADD COLUMN prompt_tokens     INT    NOT NULL DEFAULT 0 COMMENT '输入 token' AFTER changed_lines,
    ADD COLUMN completion_tokens INT    NOT NULL DEFAULT 0 COMMENT '输出 token' AFTER prompt_tokens,
    ADD COLUMN total_tokens      INT    NOT NULL DEFAULT 0 COMMENT '总 token' AFTER completion_tokens,
    ADD COLUMN cost_micros       BIGINT NOT NULL DEFAULT 0 COMMENT '成本（微元，1 元 = 1000000）' AFTER total_tokens;
