# 全局发布通道(Release Channel)实现方案

## Context(背景与目标)

开荒部署(greenfield bootstrap)时,运维者需要为整套部署指定一个**发布通道**。需求约束(已与用户确认):

1. **复用 Grail 渠道**:`release | candidate | ci`,与现有 `deploy-manifest.yaml` 里 `baremetal.artifact.grail.channel` 同一套值,不新建产品级渠道概念。
2. **全局一次选,禁止按项目钦点**:通道是**一个全局常驻值**,作用于所有走 Grail 取件的裸金属项目;UI 上不存在"某个项目单独选通道"。
3. **部署时覆盖,不回写**:覆盖发生在编排阶段(resolveManifest 的内存副本),绝不修改任何项目仓库里的 `deploy-manifest.yaml`。
4. **后期可改,仍一次改全部**:通过编排面板的控件改这个唯一值;改后**只更新常驻值,下次部署生效**(不触发自动重部)。
5. **开荒时必选**:向导新增通道步骤,运维者必须主动选择才能继续。选项含「默认(各项目清单声明)/ release / candidate / ci」;选「默认」即不覆盖、各项目沿用清单值(满足"空配置保持原行为");选显式渠道即全局覆盖。
6. **Docker 通道仅限 Release**:容器路径不使用 Grail 渠道(走镜像),向导/面板在容器路径下将通道锁定为 Release 并给出说明,不可选 candidate/ci。

落地范围:**四仓联动** —— MC-Contract(契约先行)→ Cupbearer 引擎 → Cupbearer-WebUI 代理 → Cupbearer-WebUI 前端向导。

> 前置基线:两仓 main 上的"部署版本选择器 + Grail 产物来源"在飞改动已先提交为干净基线(引擎 `dd4628d`、WebUI `eb7692e`),本方案在其之上增量开发。

---

## 数据流(设计)

```
向导通道步骤 ──(POST /deploy/release-channel {channel})──► Orchestrator 全局常驻值(落盘 settings)
编排面板控件 ──(同上)──────────────────────────────────►│
                                                          ▼
                       resolveManifest(m) 读取常驻值:
                         channel == "default"/""  → 不改(沿用 m 清单 channel)
                         channel ∈ {release,candidate,ci} → 覆盖 clone.Baremetal.Artifact.Grail.Channel
                          仅当 m.Baremetal.Artifact.Source == "grail" 时生效(内存,不回写)
```

- 通道值三态:`default`(=空,不覆盖)/ `release` / `candidate` / `ci`。
- 设置读写:HTTP `GET /api/v1/deploy/release-channel`(读当前值 + 可选值)、`POST /api/v1/deploy/release-channel`(写唯一全局值),均 `deployAuth` 保护。
- WebUI 代理透传该 GET/POST;前端 `api.ts` 封装 `getReleaseChannel()` / `setReleaseChannel(channel)`,并复用向导既有的 `setDeployPath` 在容器路径下锁 Release。

---

## 实施步骤

### 1) MC-Contract(先登记、升版、跑 drift,绿了才动代码)

文件:`MC-Contract/docs/api/openapi/ha-cupbearer.yaml`

- `info.version`:`1.10.0` → `1.11.0`(次版本,纯增量)。
- 新增两个 path:
  - `/api/v1/deploy/release-channel` GET:响应 `{ channel: enum[default,release,candidate,ci], available: enum[] }`(描述说明容器路径仅 Release)。
  - `/api/v1/deploy/release-channel` POST:`deployAuth`,请求体 `{ channel: enum[...] }`,响应回显生效值。
- 顺带以代码为准补 drift:`/deploy/run` body 增加 `target_versions`(基线已实现但契约缺)。
- 跑校验:`MC-Contract/scripts/check-openapi-validity.sh`;如有 cupbearer drift 提取脚本一并跑。**必须显式失败不降级。**

### 2) Cupbearer 引擎

- `internal/models/config.go`:`ProjectOverride` **不动**(通道不是每项目字段)。新增常量/枚举复用 `manifest/validate.go` 的 `validGrailChan`(`release|candidate|ci`)。
- `internal/orchestrator/state.go`(Store):新增独立 settings 持久化(`<dir>/release_channel.json`,与 state.json 分开,互不污染):
  - `type Settings struct { Channel string \`json:"channel"\` }`(空串/"default" = 不覆盖)。
  - `LoadSettings()/SaveSettings()`(atomic)。
- `internal/orchestrator/orchestrator.go`:`Orchestrator` 增 `channelMu sync.Mutex` + `channel string` 缓存;`New()` 载入 settings;新增 `ReleaseChannel() string`、`SetReleaseChannel(ch string) error`(校验枚举 + 落盘 + 更新缓存)。
- `internal/orchestrator/pipeline.go`(resolveManifest,**唯一收口**):在 `clone := *m` 之后、返回前施加:
  ```
  if ch := o.ReleaseChannel(); ch != "" && ch != "default" &&
     clone.Baremetal.Artifact.Source == "grail" {
      clone.Baremetal.Artifact.Grail.Channel = ch
  }
  ```
  容器/非 grail 项目天然不受影响;默认值不覆盖。
- `internal/server/handlers_deploy.go`:新增 `GetDeployReleaseChannel` / `PostDeployReleaseChannel`(校验 body 枚举 → `o.SetReleaseChannel`)。
- `internal/server/router.go`:`deploy := ...Group` 下注册 `GET/POST /release-channel`(POST 走 `deployAuth`)。

### 3) Cupbearer-WebUI 代理

- `internal/models/orchestration.go`:新增 `ReleaseChannelResp{Channel string; Available []string}` 与请求体类型。
- `internal/cupbearer/client.go`:新增 `GetReleaseChannel(ctx)`、`SetReleaseChannel(ctx, channel)` 透传上游。
- `internal/server/handlers_orchestration.go` + `router.go`:暴露 WebUI 侧 GET/POST(沿用现有 orchestration 面板鉴权边界,不扩大访问面)。

### 4) Cupbearer-WebUI 前端向导

- `frontend/src/wizard/state.ts`:wizard 状态增 `releaseChannel` 字段(默认 `"default"`)+ setter;`setDeployPath` 在切到 `"container"` 时把通道强制锁为 `release`。
- 新增向导步骤 `ChannelStep.tsx`(置于路径步骤之后、初始化之前):
  - 单选:`默认(各项目清单声明) / release / candidate / ci`,带每项释义;未选择时阻断"继续"(满足"开荒必选")。
  - 容器路径下:candidate/ci 置灰,锁 Release,展示说明「Docker 通道仅限 Release」。
  - 确认时调用 `api.setReleaseChannel(channel)`。
- `frontend/src/wizard/BootstrapWizard.tsx`:把 ChannelStep 接入 steps 数组与完成判定。
- 编排面板(`OrchestrationView.tsx` / 新增 `ReleaseChannelControl.tsx`):读 `getReleaseChannel()` 显示当前值 + 「改发布通道」控件(一次改全部);容器路径同样锁 Release 并说明。改后提示"将在下次部署生效"。
- `frontend/src/api.ts`:新增两个封装函数。

### 5) 测试(修复前先验证会失败)

- 引擎 `pipeline_test.go`(或现有 resolve 测试)新增用例:grail 清单 channel=ci,`SetReleaseChannel("release")` 后 resolveManifest 产出 release;设回 `"default"` 恢复 ci;非 grail/local_path 项目不受影响。
- 引擎 server 测试:`POST /release-channel` 枚举校验(非法值 400)、GET 回显。
- WebUI `orchestration_test.go`:仿现有 `target_versions` 透传断言,新增 release-channel GET/POST 透传用例。
- 这些用例应在改代码**前**先跑确认失败。

### 6) 门禁与收尾(遵循既定纪律)

- 引擎:`go build/vet ./...`、`go test -race -p 1 ./...`、`gofmt`。
- WebUI:`go build/vet/test -race`、`tsc --noEmit` + `vite build`。
- 契约:`check-openapi-validity.sh` + drift 校验。
- 原子提交,`--no-ff` 合并到各自 main,普通推送;报告每仓 HEAD、改动摘要、工作区是否干净。

---

## 关键文件清单(代表性)

- `MC-Contract/docs/api/openapi/ha-cupbearer.yaml`
- Cupbearer:`internal/orchestrator/state.go`、`orchestrator.go`、`pipeline.go`、`internal/server/handlers_deploy.go`、`router.go`
- WebUI:`internal/models/orchestration.go`、`internal/cupbearer/client.go`、`internal/server/handlers_orchestration.go`、`router.go`
- 前端:`frontend/src/wizard/state.ts`、新增 `ChannelStep.tsx`、`BootstrapWizard.tsx`、`OrchestrationView.tsx`、`api.ts`

## 不做(边界)

- 不新建产品级渠道、不改 Grail 取件协议、不动 `ProjectOverride` 每项目字段、不改匹配/Elo/赛季等无关语义、不扩大面板鉴权范围、不回写任何项目仓库清单。
