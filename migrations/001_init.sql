-- fixpoint 初始化表结构
-- 设计原则：只存「能被查到、能被统计」的东西。
-- agent 的中间推理过程也要落库（task_step），否则出了问题无法复盘——
-- 自动改代码最贵的成本是「不知道为什么改错了」。

CREATE TABLE IF NOT EXISTS task (
    id         VARCHAR(36)  NOT NULL COMMENT '任务 ID',
    repo_path  VARCHAR(512) NOT NULL COMMENT '目标仓库绝对路径',
    problem    TEXT         NOT NULL COMMENT '问题描述',
    status     VARCHAR(16)  NOT NULL DEFAULT 'pending' COMMENT 'pending/running/succeeded/failed/canceled',
    stage      VARCHAR(16)  NOT NULL DEFAULT '' COMMENT '失败时卡在哪个验证阶段',
    ok         TINYINT(1)   NOT NULL DEFAULT 0 COMMENT '是否通过验证',
    steps      INT          NOT NULL DEFAULT 0 COMMENT 'ReAct 轮数',
    elapsed_ms BIGINT       NOT NULL DEFAULT 0 COMMENT '总耗时毫秒',
    model      VARCHAR(64)  NOT NULL DEFAULT '' COMMENT '使用的模型',
    summary    TEXT         NULL COMMENT '模型最终结论',
    diff       MEDIUMTEXT   NULL COMMENT '生成的补丁',
    error      TEXT         NULL COMMENT '失败原因',
    created_at DATETIME(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    updated_at DATETIME(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
    PRIMARY KEY (id),
    KEY idx_task_status_created (status, created_at),
    KEY idx_task_repo (repo_path(191)),
    KEY idx_task_created (created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COMMENT='修复任务主表';

CREATE TABLE IF NOT EXISTS task_step (
    id         BIGINT       NOT NULL AUTO_INCREMENT,
    task_id    VARCHAR(36)  NOT NULL,
    seq        INT          NOT NULL COMMENT '第几轮',
    kind       VARCHAR(24)  NOT NULL COMMENT 'think/tool_call/tool_result',
    tool_name  VARCHAR(64)  NOT NULL DEFAULT '',
    content    MEDIUMTEXT   NULL,
    created_at DATETIME(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    PRIMARY KEY (id),
    KEY idx_step_task (task_id, seq)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COMMENT='任务执行步骤（审计与复盘）';
