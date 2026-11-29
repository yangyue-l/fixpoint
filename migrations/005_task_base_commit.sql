-- 记录补丁所基于的提交。
--
-- 为什么必须存：diff 本身只是一段文本，脱离基线就没有意义。没有这一列，
-- 事后既无法判断「这个补丁现在还能不能打上」，也说不清「改动发生在哪个
-- 版本之上」——而这两件事正是自动化补丁交付的前提。
--
-- 语义：worktree 创建那一刻的 HEAD。验证类任务不建 worktree，此列为空。
-- NOT NULL DEFAULT ''：加列不必回填，空串表示「历史任务，未采集」。

ALTER TABLE task
    ADD COLUMN base_commit VARCHAR(40) NOT NULL DEFAULT '' COMMENT '补丁所基于的提交（worktree 创建时的 HEAD）' AFTER diff;
