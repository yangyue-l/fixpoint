-- 记录这次任务是不是接着上一次失败的现场跑的。
--
-- 为什么要单独存：续跑有两条路径——接上工作区，或者因为现场被定时清理而
-- 从头重跑。两者的输入、成本、结论都不一样，但任务状态都是 succeeded/failed，
-- 光看状态区分不出来。没有这一列，事后无法回答「续跑到底省下功夫没有」，
-- 也无法发现「保留机制其实一直没生效」这种静默退化。
--
-- 0 且 retry_of 为空 = 首次执行；0 且 retry_of 非空 = 续跑退化成重跑。

ALTER TABLE task
    ADD COLUMN resumed TINYINT(1) NOT NULL DEFAULT 0 COMMENT '是否复用了上一次失败留下的工作区' AFTER retry_of;
