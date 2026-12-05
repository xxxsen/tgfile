# tgfile

tgfile 是一个以 Telegram 为主要内容后端、SQLite 保存元数据的文件服务，提供 S3、
文件直链、WebDAV、Web 管理后台和逻辑备份。

## 使用与开发

| 文档 | 内容 |
|---|---|
| [配置与权限](docs/07-configuration.md) | 完整配置示例、账号权限、功能开关和缓存约束 |
| [部署与运行](docs/08-deployment.md) | Docker Compose、二进制启动、持久化目录和升级边界 |
| [S3 客户端使用](docs/09-s3-usage.md) | AWS CLI、s3cmd、Multipart 和兼容边界 |
| [备份与维护](docs/10-backup-and-maintenance.md) | HTTP/CLI 逻辑备份、dry-run、只读审计和 key 校验 |
| [本地开发与验证](docs/11-development.md) | 本地启动、构建检查、手动 soak 和 stress 测试 |

## 架构与设计

| 文档 | 内容 |
|---|---|
| [系统架构](docs/01-architecture.md) | 系统边界、组件职责、认证、缓存和删除状态机 |
| [数据与存储模型](docs/02-data-and-storage-model.md) | 数据表、路径引用、migration 和兼容性不变量 |
| [核心流程与接口设计](docs/03-core-flows-and-api.md) | S3、文件直链、其他 HTTP 接口和命令语义 |
| [WebDAV 协议与资源模型](docs/04-webdav-protocol.md) | 资源、属性、锁、同步和配额 |
| [逻辑备份格式与恢复模型](docs/05-logical-backup.md) | 归档格式、持久化任务、恢复事务和权限 |
| [Web 管理后台](docs/06-web-management.md) | 管理功能、会话、安全边界和接口约定 |
