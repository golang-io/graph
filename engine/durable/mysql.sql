-- Graph 完整建表脚本，适用于 MySQL 8+ 的空库。请先选择目标数据库。
-- 完整部署执行全部三条建表语句；独占压测库仅执行前两条（Task、Run）。
-- 三张表的 CreatedAt、UpdatedAt 均由应用写入，精度为毫秒。

-- 工作流实例：保存图快照、执行策略、输入输出及父子任务关系。
-- immediate 只写公共列，durable 另用 Awaited、租约和 Result 列。
CREATE TABLE `tb_graph_task` (
  `TaskID` varchar(64) NOT NULL,
  `TicketID` varchar(64),
  `EngineKind` varchar(32),
  `GraphID` varchar(64),
  `GraphVersion` bigint,
  `Version` bigint,
  `Status` varchar(16),
  `Policy` longtext,
  `Input` longtext,
  `Output` longtext,
  `Error` longtext,
  `Paused` tinyint(1),
  `ParentTaskID` varchar(64),
  `ParentRunID` varchar(64),
  `Slot` varchar(64),
  `Depth` bigint,
  `Graph` longtext,
  `StartedAt` datetime(3),
  `FinishedAt` datetime(3),
  `CreatedAt` datetime(3),
  `UpdatedAt` datetime(3),
  `Awaited` tinyint(1),
  PRIMARY KEY (`TaskID`),
  KEY `IdxTaskList` (`EngineKind`,`ParentTaskID`,`StartedAt`,`TaskID`),
  KEY `IdxTaskTicket` (`TicketID`),
  KEY `IdxTaskEngine` (`EngineKind`,`Status`),
  KEY `IdxTaskGraph` (`GraphID`,`StartedAt`),
  KEY `IdxTaskStatus` (`Status`),
  -- 读取父任务仍在等待的子任务，排除已处理的历史行。
  KEY `IdxTaskParent` (`ParentTaskID`,`Awaited`),
  KEY `IdxTaskAwaited` (`Awaited`,`Status`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

-- Run 同时保存执行状态和调度队列，领取与租约恢复分别使用时间范围索引。
CREATE TABLE `tb_graph_run` (
  `RunID` varchar(64) NOT NULL,
  `TaskID` varchar(64),
  `EngineKind` varchar(32),
  `NodeID` varchar(64),
  `FromEdgeID` varchar(64),
  `Seq` bigint,
  `Outputs` longtext,
  `State` longtext,
  `Output` longtext,
  `Arrivals` longtext,
  `Status` varchar(16),
  `WaitReason` varchar(16),
  `AvailableAt` bigint,
  `Attempt` bigint,
  `Error` longtext,
  `StartedAt` datetime(3),
  `CreatedAt` datetime(3),
  `UpdatedAt` datetime(3),
  `LeaseUntil` bigint,
  `LeaseToken` bigint,
  `LostCount` bigint,
  `Result` longtext,
  PRIMARY KEY (`RunID`),
  -- 整组读取只按 TaskID 过滤，领取和完成时不需要更新此索引。
  KEY `IdxRunTask` (`TaskID`),
  KEY `IdxRunClaim` (`EngineKind`,`Status`,`AvailableAt`),
  KEY `IdxRunLease` (`EngineKind`,`Status`,`LeaseUntil`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

-- 工作流定义：同一 GraphID 下的版本号唯一。
CREATE TABLE `tb_graph_definition` (
  `RowID` varchar(64) NOT NULL,
  `GraphID` varchar(64),
  `Version` bigint,
  `Name` varchar(256),
  `Description` varchar(2048),
  `Graph` longtext,
  `UI` longtext,
  `Engine` varchar(64),
  `Label` varchar(512),
  `Deleted` tinyint(1),
  `CreatedAt` datetime(3),
  `UpdatedAt` datetime(3),
  PRIMARY KEY (`RowID`),
  UNIQUE KEY `IdxDefinitionVersion` (`GraphID`,`Version`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
