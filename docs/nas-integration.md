# NAS 只读接入

## 阶段 0 边界

服务只读挂载现有 `gotohp` 状态目录和日志，不写入：

```text
/var/services/homes/<user>/.local/state/gotohp
/var/services/homes/<user>/gotohp-upload.log
```

解析规则：

1. 先复制状态文件到监控服务自己的 `/work/snapshots/`。
2. 解析复制后的快照，不解析正在写入的原文件。
3. 记录快照生成时间与源文件 mtime。
4. 页面展示“数据截至快照时间”。

禁止行为：

- 修改 `upload-status.json`、`upload-ledger.json` 或 journal。
- 调用现有 `gotohp-upload.sh`。
- 修改 DSM 任务计划。
- 在阶段 0 启用上传、重试或删除按钮。

## 需要用户确认

- 相册实际根目录与子目录范围。
- 是否存在外接盘或可离线目录。
- DSM 版本、Container Manager 支持的 Compose 版本。
- 容器运行用户的 UID/GID 与目录权限。
- 前端访问是仅内网、DSM 账号认证，还是反向代理 HTTPS。
- 通知渠道：已确认 Bark 官方服务器 + 邮件（SMTP），见开发计划第 6 节。
- 已确认：黑群晖 DSM 7.2 x86_64，部署走 DSM 网页，SSH 仅可选。

## 上线检查

- 只读挂载验证：尝试写状态文件必须失败。
- 快照解析验证：页面统计与状态文件一致。
- 现有上传任务连续运行不受影响。
- 数据库和日志权限仅授权容器用户与 DSM 管理员。
