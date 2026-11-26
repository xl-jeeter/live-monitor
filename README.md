# 直播监控（Live Monitor）

监控 **B站 / 抖音 / 虎牙 / 斗鱼** 的直播状态，主播一开播就通过 **QQ 官方机器人**（或通用 Webhook）推送提醒。单二进制 + SQLite，Docker 一键部署，无任何前端构建步骤与境外依赖。

```
┌──────────────┐   轮询(60s ±10%)   ┌───────────────────────────────────────┐
│ 平台解析器    │ ←──────────────── │ 调度器（每房间一个 timer）             │
│ B站/抖音/     │                   │   ↓                                   │
│ 虎牙/斗鱼     │ ────────────────→ │ 状态机：unknown → live → offline       │
└──────────────┘   Status{…}       │   防抖：连续 2 次一致才确认             │
                                   │   ↓ 仅状态跳变时                       │
                                   │ 通知器 → QQ Bot / Webhook（失败重试3次）│
                                   │   ↓                                   │
                                   │ SQLite（房间/设置/通知历史）            │
                                   └───────────────┬───────────────────────┘
                                                   │ SSE
                                            ┌──────▼──────┐
                                            │  Web UI     │ 监控页 / 设置页 / 登录页
                                            └─────────────┘
```

---

## 目录

- [快速开始](#快速开始)
- [架构说明](#架构说明)
- [真机验证结果](#真机验证结果)
- [配置 QQ 机器人](#配置-qq-机器人)
- [HTTP 接口](#http-接口)
- [开发与测试](#开发与测试)
- [平台接口备忘](#平台接口备忘)
- [常见问题](#常见问题)

---

## 快速开始

### 方式零：用现成镜像（最快）

已发布到 Docker Hub：`xilianghe/live-monitor`

```bash
mkdir -p data && sudo chown $(id -u):$(id -g) data

docker run -d --name live-monitor \
  --restart unless-stopped \
  -p 8080:8080 \
  -v "$PWD/data:/data" \
  -e ADMIN_PASSWORD='换成你的强密码' \
  -e TZ=Asia/Shanghai \
  xilianghe/live-monitor:latest
```

打开 `http://<服务器IP>:8080` 即可。

> ⚠️ 宿主机 `./data` 必须先创建且属主与容器内用户一致（默认 uid 1000），
> 否则 SQLite 会报 `unable to open database file`。详见下方「容器起不来」。

### 方式一：从源码构建（Docker）

```bash
git clone <本仓库> live-monitor && cd live-monitor

# 1. 配置密码与运行用户（重要，见下方说明）
cp .env.example .env
# 编辑 .env：至少改 ADMIN_PASSWORD

# 2. 构建并启动
docker compose up -d --build

# 3. 验收：应返回 JSON
curl localhost:8080/api/auth/config
# {"defaultPassword":false,"version":"1.0.0"}
```

浏览器打开 `http://<服务器IP>:8080`，用 `ADMIN_PASSWORD` 登录。

> 如果返回 `{"detail":"Not Found"}` 或连接被拒，说明 8080 上跑的不是本服务
> （被别的程序占了），见下方「端口被占用」。

> **`.env` 里建议同时设置 `PUID` / `PGID`**：容器以非 root 用户运行，
> 必须与宿主机 `./data` 目录的属主一致，否则 SQLite 会报
> `attempt to write a readonly database`。
>
> ```bash
> id -u   # 例如 1000
> id -g   # 例如 1000
> ```
>
> 把这两个数字填进 `.env` 的 `PUID` / `PGID`。
> 若 `./data` 已被 root 创建过，先 `sudo rm -rf ./data` 再启动。

**端口被占用？** compose 里写的是 `8080:8080`。如果宿主机 8080 已被占用，
修改 `docker-compose.yml` 的 ports 为例如 `"18080:8080"`，然后访问 18080。

### 方式二：本地运行

```bash
# Go 1.22+
export GOPROXY=https://goproxy.cn,direct
export ADMIN_PASSWORD='你的密码'
export DB_PATH=./data/monitor.db
export LISTEN_ADDR=:8080

go run ./cmd/server
```

### 真机探测（不开服务，直接看四个平台解析结果）

```bash
./scripts/probe.sh
# 只测部分平台
./scripts/probe.sh bilibili huya
```

---

## 架构说明

### 目录结构

```
.
├── cmd/
│   ├── server/            # 服务入口
│   └── probe/             # 真机探测工具（scripts/probe.sh 调用）
├── internal/
│   ├── config/            # 环境变量
│   ├── platform/          # 四个平台解析器 + HTTP 工具
│   │   ├── bilibili.go    # 两步：room_init → get_info
│   │   ├── douyin.go      # ttwid 缓存 + webcast 接口
│   │   ├── huya.go        # mp.huya.com profileRoom
│   │   ├── douyu.go       # douyu.com/betard
│   │   ├── http.go        # UA / 10s 超时 / 失败重试 1 次
│   │   ├── testdata/      # 真实接口响应（测试夹具）
│   │   └── *_test.go
│   ├── monitor/           # 调度器 + 状态机 + 防抖
│   ├── notify/            # 通知抽象 + QQ Bot + Webhook + 重试
│   │   ├── notify.go      # Notifier/Sender 接口、退避重试
│   │   ├── qq.go          # QQ OpenAPI v2（token 缓存/业务码判定）
│   │   ├── webhook.go     # 通用 JSON POST
│   │   └── multi.go       # 多渠道聚合 + 配置热更新
│   ├── store/             # SQLite（modernc.org/sqlite，纯 Go）
│   └── web/               # HTTP API + SSE + 会话
│       ├── server.go      # 路由与 API
│       ├── session.go     # HMAC 签名 Cookie（30 天）
│       ├── sse.go         # SSE hub（2 秒心跳）
│       ├── qqcallback.go  # QQ 回调（Ed25519 验证 + 提取 openid）
│       ├── pages.go       # 页面路由
│       └── static/        # 内嵌前端（embed.FS）
│           ├── login.html
│           ├── app.html
│           ├── app.js
│           └── style.css
├── scripts/probe.sh       # 真机验证脚本
├── Dockerfile             # 多阶段构建（无 node）
├── docker-compose.yml
└── .env.example
```

### 关键设计

**调度器（`internal/monitor`）**
- 每个**启用的**房间一个独立 goroutine + timer，互不阻塞
- 间隔 = 设置值 × `(1 ± 10%)` 随机抖动，避免同一秒集中请求
- 启动时额外随机延迟 0–3 秒，避免服务重启瞬间打爆平台
- 房间增删改只重启对应 worker（`SyncRoom`），不动其他房间

**状态机与防抖**

```
unknown ──(连续2次 live)──→ live ──(连续2次 offline)──→ offline
   │                            ↑                          │
   └──(连续2次 offline)──────────┴─────(连续2次 live)──────┘
   静默确认，不通知               状态跳变才通知
```

- `pending_state` + `pending_count` 落库：**服务重启也不会丢防抖进度**
- 探测失败（网络/解析错误）**不改变状态**，只记录 `last_error`，UI 显示黄色「检测异常」
- 轮播/回放（B站 `live_status=2`、虎牙 `REPLAY`）视为未开播，但 UI 显示「轮播」
- ⚠️ **同一状态绝不重复通知**——这是本系统的核心不变式，由
  `internal/monitor/monitor_test.go` 的多个用例锁定

**通知（`internal/notify`）**
- 接口抽象：`Notifier`（单渠道）/ `Sender`（聚合），测试可注入假实现
- QQ Bot：access_token 缓存 7200 秒，**过期前 60 秒刷新**；401/业务码 11244 时刷新后重试
- **业务错误也返回 HTTP 200**，因此必须判 body 里的 `code` / `err_code`（已实现并有测试）
- 失败重试 3 次，指数退避（1s → 2s → 4s）；4xx 与凭据错误不重试
- 每个接收目标的结果单独落库，UI 可见最近 100 条

**鉴权（`internal/web/session.go`）**
- 单一管理员密码（`ADMIN_PASSWORD`）
- HttpOnly Cookie，HMAC-SHA256 签名，30 天有效
- 签名密钥首次启动随机生成并持久化到 SQLite（`meta` 表），重启不掉登录
- 常量时间比较密码与签名，防时序侧信道
- `/api/*` 除 `/api/auth/*` 与 `/api/qq/callback` 外全部校验

**数据库**：`/data/monitor.db`，WAL 模式，单写者互斥锁。
表：`rooms` / `settings` / `events` / `user_messages` / `meta`。

---

## 真机验证结果

`scripts/probe.sh` 于 **2026-11-26 17:19 CST** 与本机实测（四个平台均成功解析）：

```
直播监控 · 真机探测  2026-11-26 17:19:42 CST
==========================================

【B站】房间 1883358196（146ms）
  结果：🔴 直播中
  标题：LVG vs PV
  主播：CS-advent
  开播：2026-11-26 13:50:24
  人气：165.1万

【抖音】房间 768392702185（1.047s）
  结果：⚫ 未开播
  标题：天才少年
  主播：悟悟(26号播)
  开播：-
  人气：-

【虎牙】房间 10188（251ms）
  结果：🔴 直播中
  标题：够爷们
  主播：DANK1NG
  开播：-
  人气：589.9万

【斗鱼】房间 9263298（324ms）
  结果：🔴 直播中
  标题：小丑雪国即将返厂！
  主播：若若跑的贼快
  开播：2026-11-26 00:23:11
  人气：-
```

补充：抖音范例房间 `768392702185` 当前处于「已结束」状态（`status=4`），
另外用正在直播的 `170447729263` 验证过解析器能正确识别 `status=2` 直播中：

```
【抖音】房间 170447729263
  结果：🔴 直播中
  标题：本质3300高手接不到单子沦落到一个墨镜上超影（3200以下禁止我）
  主播：小白朽（下午一点播）
```

服务端端到端验证（登录 → 添加四个平台真实房间 → 查询状态）：

```
$ curl -s -b cookies.txt localhost:8080/api/rooms
bilibili  B站   CS比赛    live
douyin    抖音  抖音测试   live
huya      虎牙  DANK1NG   live
douyu     斗鱼  若若      live
```

**真实服务上的实测**（本地起一个 Webhook 接收端作为通知目标）：

```console
$ # 添加一个正在直播的抖音房间（首次探测即确认状态）
$ curl -s -b cookies.txt -X POST localhost:18080/api/rooms \
    -H 'Content-Type: application/json' \
    -d '{"platform":"douyin","room_id":"170447729263","alias":"跳变测试"}'
state= live

$ # 事件表：产生 1 条开播通知
$ curl -s -b cookies.txt 'localhost:18080/api/events?limit=10'
live 跳变测试 success= True attempts= 1

$ # Webhook 接收端确实收到了 type=live 的推送
$ grep -c '^HOOK' hook.log
1

$ # 随后连续检测 5 次，状态未变
$ for i in 1 2 3 4 5; do curl -s -b cookies.txt -X POST localhost:18080/api/rooms/1/check; done
$ curl -s -b cookies.txt 'localhost:18080/api/events?limit=10'
事件总数: 1
  live 跳变测试 True
$ grep -c '^HOOK' hook.log
1        # 仍然只有 1 次推送 —— 状态未变不重复通知
```

### 通知「只发一次」的证明

**单元测试**（`internal/monitor/monitor_test.go`）用假 notifier 注入，覆盖：

| 用例 | 断言 |
|---|---|
| `TestNotifyOnlyOnTransition` | unknown→live 确认后通知 1 次；再探测 4 次仍是 1 条 |
| `TestDebounceIgnoresSingleBlip` | 平台抖动 1 次 offline 不改变状态、不通知 |
| `TestOfflineNotifiesOnce` | 完整生命周期（开播+下播）恰好 2 条通知 |
| `TestUnknownToOfflineSilent` | 服务启动时房间本就未开播 → 不通知 |
| `TestErrorKeepsState` | 探测失败不改变状态、不误报下播 |
| `TestSchedulerNotifiesOncePerTransition` | 调度器运行中，状态稳定后追加 20 次检测，通知数不变 |

跑一遍看结果：

```bash
go test ./internal/monitor/ -v
```

---

## 配置 QQ 机器人

### 1. 创建机器人

1. 打开 [q.qq.com](https://q.qq.com)（QQ 开放平台），登录后创建**机器人**应用
2. 在「开发设置」里拿到 **AppID** 与 **AppSecret**
3. 在「功能配置」里开通 **私聊 / 群聊** 消息能力
4. （可选）在「回调配置」里填入下方回调地址，用于自动获取 openid

### 2. 在设置页填写

> **已经在别处跑着 QQ 机器人（比如 Hermes）？可以复用，不用新建。**
> 发送消息只需要 AppID + AppSecret 取 token，同一个机器人可以被多个程序用来发消息；
> 只有「收消息 / 抓 openid」才需要独占回调地址。所以直接填现有机器人的凭据，
> 接收目标填好 openid 就能用。

登录 → **设置** → **通知设置**：

- `QQ 机器人 AppID`：填 AppID
- `AppSecret`：填 Secret（保存后不再回显，只显示「已配置」）
- `QQ 接收目标`：添加 `user` 或 `group` 类型的 openid
- 点 **保存通知设置** 后再点 **发送测试通知**，成功会显示平台返回的 JSON

> 配置保存在 SQLite 里而不是环境变量：保存即热重载，无需重启；
> 也避免密钥散落在环境变量里被 `docker inspect` 看到。

### 3. openid 怎么拿

openid 是**每个用户/群对该机器人唯一**的 ID，无法从 QQ 号推导，有两种获取方式：

**方式 A：通过回调自动提取（推荐，设置页已内置）**

1. 在 QQ 开放平台「回调配置」里填回调地址：
   `https://你的域名/api/qq/callback`
   （开放平台**只接受 80/443/8080/8443 端口**的 HTTPS 地址；本地调试可用内网穿透）
2. 在开放平台勾选事件：`C2C_MESSAGE_CREATE`（私聊）、`GROUP_AT_MESSAGE_CREATE`（群 @）
3. 让用户**私聊机器人发一条消息**（群里则是 @机器人 发消息）
4. 回到设置页「获取 QQ openid」面板 → 点 **刷新** → 出现消息列表
5. 点 **用作接收目标** → 再点 **保存通知设置**

后端同时会把 openid 打进日志，方便排查：

```
[qq-callback] C2C_MESSAGE_CREATE openid=USER_OPENID_xxx nickname=张三
```

> 回调地址验证（`op=13`）的 Ed25519 签名已在 `internal/web/qqcallback.go` 实现，
> 算法与官方文档示例一致，并有单元测试用官方示例数据校验签名结果。

**方式 B：从日志里找**

如果没配回调，也可以让用户先私聊机器人，然后执行：

```bash
docker compose logs live-monitor | grep -i openid
```

### 4. 主动消息的限制（务必知道）

本系统发送的是**主动消息**（不带 `msg_id`）。QQ 官方对主动消息有额度限制
（通常每月每用户/每群只有几条）。如果房间频繁开关播导致额度耗尽，平台会返回
业务错误码——这些错误会完整记录在「通知历史」里，不会静默丢失。

降低额度消耗的办法：
- 把轮询间隔调大（例如 120 秒），减少误判
- 保持防抖阈值为 2（默认），避免平台抖动引发无效通知
- 关注「通知历史」里的失败记录，及时调整

### 5. 通用 Webhook

除 QQ 外还可配置任意 Webhook URL（供 ClawBot 等渠道）。请求体：

```json
{
  "type": "live",
  "title": "🔴 B站 开播提醒",
  "content": "**直播间**：老王\n\n**主播**：老王",
  "markdown": "## 🔴 B站 开播提醒\n\n...\n\n[点击进入直播间](https://live.bilibili.com/1)",
  "platform": "bilibili",
  "room_id": 1,
  "room_name": "老王",
  "link": "https://live.bilibili.com/1",
  "timestamp": "2026-11-26T17:00:00+08:00"
}
```

若配置了「Webhook 校验密钥」，会附带请求头 `X-Webhook-Secret: <密钥>`。

---

## HTTP 接口

所有接口返回 JSON。除标注「公开」外都需要登录 Cookie，未登录返回 401。

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/api/auth/config` | **公开**。登录页配置（是否默认密码、版本） |
| POST | `/api/auth/login` | **公开**。`{"password":"..."}`，成功下发 HttpOnly Cookie |
| POST | `/api/auth/logout` | **公开**。清除 Cookie |
| GET | `/api/auth/me` | **公开**。当前登录状态 |
| GET | `/api/rooms` | 房间列表（含状态、上次变更时间、直链） |
| POST | `/api/rooms` | 新增 `{platform, room_id, alias}`，会自动检测一次 |
| PUT | `/api/rooms/{id}` | 修改 `{alias?, enabled?}` |
| DELETE | `/api/rooms/{id}` | 删除 |
| POST | `/api/rooms/{id}/check` | 立即检测，返回最新解析结果 |
| GET | `/api/settings` | 全局设置（secret 字段只返回 `has_secret`） |
| PUT | `/api/settings` | 保存设置（secret 传空字符串表示不修改） |
| POST | `/api/settings/test-notify` | 发送测试通知，返回平台真实响应 |
| GET | `/api/settings/qq-recent-messages` | 回调收到的最近消息（用于提取 openid） |
| GET | `/api/status` | 概览：房间总数 / 在播 / 今日通知数 |
| GET | `/api/events?limit=100` | 通知历史 |
| GET | `/api/stream` | SSE：`room` / `rooms` / `event` 事件 + 2 秒心跳 |
| POST | `/api/qq/callback` | **公开**。QQ 机器人回调（Ed25519 验证） |

### 示例

```bash
# 登录（保存 Cookie）
curl -c cookies.txt -X POST localhost:8080/api/auth/login \
  -H 'Content-Type: application/json' \
  -d '{"password":"你的密码"}'

# 添加房间（room_id 可直接粘贴直播间链接）
curl -b cookies.txt -X POST localhost:8080/api/rooms \
  -H 'Content-Type: application/json' \
  -d '{"platform":"huya","room_id":"https://www.huya.com/10188","alias":"DANK1NG"}'

# 立即检测
curl -b cookies.txt -X POST localhost:8080/api/rooms/1/check

# 实时事件流
curl -N -b cookies.txt localhost:8080/api/stream
```

### SSE 事件

```
event: hello          # 连接建立
event: room           # 单个房间状态更新（data 为房间对象）
event: rooms          # 房间列表变更（增删改后）
event: event          # 发生了开播/下播通知
: ping                # 每 2 秒心跳（SSE 注释行）
```

---

## 开发与测试

```bash
# 国内网络
export GOPROXY=https://goproxy.cn,direct

# 全部测试
go test ./...

# 详细输出
go test ./... -v

# 只测状态机（「只通知一次」的核心验收）
go test ./internal/monitor/ -v

# 竞态检测
go test -race ./...

# 格式化
gofmt -w .

# 真机探测
./scripts/probe.sh
```

测试夹具 `internal/platform/testdata/*.json` 全部来自**真实接口响应**
（抓取于 2026-11-26），测试通过改写请求 Host 把解析器指向本地 mock server，
因此测试不需要联网、也不会因平台限流而失败。

---

## 平台接口备忘

以下是实施时实际抓包核实的结果，与需求文档有出入的地方已标注。

### B站

```
GET https://api.live.bilibili.com/room/v1/Room/room_init?id={roomId}
  -> data.room_id（真实房间号）, data.live_status
GET https://api.live.bilibili.com/room/v1/Room/get_info?room_id={realRoomId}
  -> data.live_status: 0 未开播 / 1 直播中 / 2 轮播
     data.title, data.online, data.live_time（"2026-11-26 13:50:24"）
     data.uid
```

**差异说明**：
- 需求文档说 `get_info` 里有 `anchor_info.base_info.uname`，**实测该字段不存在**。
  改为额外请求 `live_user/v1/Master/info?uid={uid}` 取 `data.info.uname`。
  该请求失败不影响主状态（只影响主播名展示）。
- Headers 需要 `Referer: https://live.bilibili.com/`。
- `live_status=2`（轮播）按未开播处理，UI 显示「轮播」。

### 抖音

```
# 1. 落地页拿 ttwid
GET https://live.douyin.com/{webRid}
  -> Set-Cookie: ttwid=...（HttpOnly）

# 2. 带 Cookie 调 webcast
GET https://live.douyin.com/webcast/room/web/enter/?aid=6383&...&web_rid={webRid}
  Header: Cookie: ttwid=...; Referer: https://live.douyin.com/
  -> data.data[0].status: 2 直播中 / 4 已结束
     data.data[0].title, data.user.nickname
```

**差异说明 / 坑**：
- `data.data` 为**空数组**时表示未开播/已下播；但实测用户给的范例房间
  `768392702185` 会返回 `data.data[0].status=4`（已结束），**不是空数组**。
  两种情况都按未开播处理，且 `Raw` 里保留原始 JSON 便于排查。
- 部分房间（实测 `52485450568`）会返回风控：
  `{"data":{"prompts":"该内容暂时无法无法查看"},"status_code":4001038}`。
  解析器把非 0 的 `status_code` 视为 ttwid 失效，**刷新 ttwid 后重试一次**；
  仍然失败则报错（UI 显示「检测异常」），不会误判为开播/下播。
- ttwid 缓存 30 分钟，所有房间共享。
- `user_count_str` 在 `data.data[0]` 与 `data.data[0].room_view_stats` 里都有，优先后者。
- 响应体较大（约 600KB），HTTP 层限制 8MB 上限。测试夹具做了精简（只保留解析用字段）。

### 虎牙

```
GET https://mp.huya.com/cache.php?m=Live&do=profileRoom&roomid={roomId}&showSecret=1
  -> data.liveStatus: "ON" / "OFF" / "REPLAY"
     data.liveData.introduction（标题）, data.liveData.totalCount（人气）
     data.profileInfo.nick（主播昵称）, data.profileInfo.avatar180（头像）
```

**差异说明**：
- 需求文档写的 `data.profileInfo.nickname`，实测字段名是 **`nick`**。
- `REPLAY`（回放）按未开播处理，UI 显示「轮播」。
- 人气 `totalCount` 是整数（如 5697196），展示时格式化为「569.7万」。
- 不需要 Cookie，带 `Referer: https://www.huya.com/` 即可。

### 斗鱼

```
GET https://www.douyu.com/betard/{roomId}
  Header: Referer: https://www.douyu.com/{roomId}
  -> room.show_status: 1 直播中 / 2 未开播
     room.room_name（标题）, room.nickname（主播）, room.owner_avatar（头像）
     room.show_time（开播 Unix 秒）, room.videoLoop（回放标记）
```

**差异说明**：
- 房间不存在时返回 `{"error":"..."}` 且没有 `room` 字段，解析器会报错
  （UI 显示「检测异常」），而不是误判为未开播。
- `show_time` 是 Unix 秒，统一按**北京时间**格式化为 `2006-01-02 15:04:05`
  （容器默认 UTC 时区，已显式转换）。
- 响应约 100KB，包含大量推荐位信息，解析器只取 `room` 字段。

### 通用

- 所有请求带 Chrome UA、10 秒超时、失败重试 1 次（网络错误 / 5xx / 429）
- 解析失败不会 panic：错误与响应片段写入日志（`[platform:xxx] 房间 y 在 z 阶段解析失败`）
- `Raw` 字段保留原始响应，前端「立即检测」里可直接查看

---

## 常见问题

### 容器起不来，日志报 `readonly database`

容器以非 root 用户运行，与宿主机 `./data` 属主不一致。在 `.env` 里设置：

```bash
PUID=$(id -u)
PGID=$(id -g)
```

然后 `docker compose up -d --build`。若目录已被 root 创建：`sudo rm -rf ./data`。

### `curl localhost:8080/api/auth/config` 返回 404

说明 8080 上跑的不是本服务（被别的程序占用了）。检查 `ss -ltnp | grep 8080`，
改 compose 的端口映射，例如 `"18080:8080"`。

### 登录后一直跳回登录页

- 浏览器禁用了 Cookie？本系统依赖 HttpOnly Cookie
- 通过 HTTPS 反代访问时，Cookie 的 `Secure` 属性未开启——当前实现为兼容
  本地 http 调试未设置 `Secure`，功能正常但建议在反代层强制 HTTPS
- 反向代理换了域名？Cookie 绑定当前域名

### 收不到 QQ 通知

按顺序排查「设置 → 通知历史」和日志：

1. **未配置**：通知历史里没有记录，设置页点「发送测试通知」会提示「未配置」
2. **凭据错误**：测试通知返回 `code=10004 机器人不存在` 之类——AppID/Secret 填错
3. **openid 错误**：返回 `code=304003` 之类参数错误——openid 不对，重新用回调提取
4. **主动消息额度耗尽**：返回频控类错误码——这是平台限制，见上文「主动消息的限制」
5. **真实失败会重试 3 次**（间隔 1s/2s/4s），最终结果与平台原始响应都记录在通知历史里

### 卡片显示「检测异常」（黄点）

表示最近一次探测失败（网络超时、平台风控、房间号错误等）。状态**不会**因此改变，
鼠标悬停卡片可看到具体错误。在「设置 → 房间管理 → 立即检测」可看到完整原始响应。

### 抖音一直「检测异常」

多为 ttwid 被风控。系统会自动刷新一次 ttwid，若仍失败：

- 检查服务器能否直连 `live.douyin.com`
- 降低轮询频率（间隔调大），减少触发风控
- 若错误信息是 `status_code=4001038`，通常是该房间本身受限

### 通知太频繁

- 调大轮询间隔
- 关闭「下播也通知」
- 防抖阈值固定为 2（连续 2 次一致才确认），不建议改小

### 如何备份数据

只需备份 `./data/monitor.db`（WAL 模式下建议先停容器，
或同时备份 `monitor.db-wal` / `monitor.db-shm`）。

### 如何修改密码

改 `.env` 的 `ADMIN_PASSWORD` 后 `docker compose up -d`。
已签发的 Cookie 在 30 天内仍然有效（无状态会话的固有特性）；
如需立即失效所有会话，删除数据库中的 `meta` 表 `session_secret` 行并重启。

---

## 技术栈

| 层 | 选型 | 说明 |
|---|---|---|
| 后端 | Go 1.22+，标准库 `net/http` | 无 Web 框架 |
| 数据库 | SQLite（`modernc.org/sqlite`） | 纯 Go，无 CGO，交叉编译无忧 |
| 前端 | 原生 HTML/CSS/JS，`embed.FS` 内嵌 | 无 npm / 无构建步骤 / 无境外 CDN |
| 部署 | 多阶段 Dockerfile + compose | 运行镜像基于 alpine，约 20MB |
