# 编排器对接接口（HA-Services-Deployer 消费）

Tinyvisor 作为目标机进程管理器，被 HA-Services-Deployer 的裸金属编排能力
驱动。本文档记录编排器依赖的接口约定（2026-11-08 增补）。

## 稳定句柄：脚本名唯一

- 创建/更新脚本时强制 `name` 唯一，重名返回 `409 {"error":"脚本名称已存在"}`。
- 编排器一律以 `name`（= 项目 ID）寻址，不依赖内部生成的 `script-*` ID。

## 按名端点

| 端点 | 语义 |
|---|---|
| `GET /api/scripts/by-name/:name` | 解析脚本；不存在 404 |
| `PUT /api/scripts/by-name/:name` | 幂等 upsert：不存在创建（201, `created:true`），存在更新（200, `created:false`）；路径中的 name 覆盖请求体 |
| `POST /api/scripts/by-name/:name/restart` | 原子重启（见下） |
| `POST /api/scripts/:id/restart` | 同上（按 ID） |

鉴权与其它端点一致：`X-Minivisor-Key` 头（或 `?key=`）。

## 原子重启

`restart` = 运行中则停止（等待退出，超时强制结束）后启动；未运行则直接启动。
单次调用完成，避免 stop/start 分两次调用时与自动重启观察窗竞态。

## 进程托管：tmux 后端

- 目标机必须安装 `tmux`（PATH 可见），Tinyvisor 启动时缺失则直接报错退出。
- 每个脚本会话由独立的 tmux server 托管，进程挂在 tmux server 下而不是
  Tinyvisor 下：Tinyvisor 自身重启/升级后自动接管存活会话，服务进程 PID 不变、
  输出续传（接管窗口期间输出由 tmux 缓冲），编排器无需因 Tinyvisor 重启而重启服务。

## 编排器侧的脚本约定

- 脚本内容必须以 `exec <二进制>` 结尾：停止信号（SIGTERM，超时后 SIGKILL）
  发给 tmux pane 的前台进程，即 bash 本身；`exec` 后服务进程取代 bash，
  才能直接收到停止信号（否则信号只到 bash，不保证传导给子进程）。
- `workDir` 为部署根目录；脚本以 `exec ./current/<二进制>` 方式指向生效版本软链。
- 编排器按 `restartPolicy`/`autoStart` 声明登记；内容无漂移时不重写脚本。

## 健康分工

Tinyvisor 只管进程存活（tmux 会话在否）与按策略重启；应用级健康探测
（HTTP 探针）由编排器按各项目 Manifest 执行，不在 Tinyvisor 内实现。
