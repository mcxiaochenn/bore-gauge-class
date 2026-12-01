# 内径百分表实训 · 课堂系统

老师登录后投影二维码，学生手机扫码签到，完成「结构认知 / 模拟调零 / 表盘读数」三个模块，进度和成绩实时同步到教师大屏，可一键导出成绩 CSV。

前后端分离：**前端是纯静态页面**（丢 EdgeOne / 任意 CDN），**后端是 Go 单二进制**（跑 Docker，只提供 JSON API）。**多老师账号**，每人一个独立房间和一条独立的学生入口。

```
   学生手机 / 教师大屏
          │
          ▼
   ┌──────────────┐      跨域 XHR（Bearer token）   ┌────────────────────┐
   │   EdgeOne    │ ─────────────────────────────► │  Go API（Docker）   │
   │ index.html   │                                │  /api/auth/*        │
   │ admin.html   │ ◄───────────────────────────── │  /api/login         │
   │ student.html │            JSON                │  /api/board  …      │
   └──────────────┘                                └─────────┬──────────┘
                                                             ▼
                                                       data.json（卷）
                                              账号表 + 每个老师一个房间
```

## 账号体系

三级角色，权限逐级收窄：

| 角色 | 能干什么 |
|---|---|
| `owner` | 超级管理员。改任何人的密码、建/删 admin 与 user、管理自己的密码。**不能被删除**，也不允许新建第二个 owner |
| `admin` | 管理员。建/删 **user**、重置 user 的密码；看不到也动不了 admin 和 owner |
| `user` | 普通老师。只能改自己的密码，看自己的看板 |

- 首次启动自动创建 owner 账号 `admin`，初始密码由 `ADMIN_PASSWORD` 决定，代码里的默认值见 `main.go` 顶部的 `defaultAdminPass`。**部署后第一件事就是登录改掉它。**
- 后台是 `admin.html`：账号列表、建号、删除、重置他人密码、改自己的密码。`owner` 和 `admin` 都能进，界面按角色显示可操作项。
- 每个账号 = 一个老师 = 一个独立房间：学生、成绩、课堂动态、导出、清空全部按账号隔离。
- 删账号会连带删掉他的房间数据，并立刻踢掉他的登录；重置密码同样会把他踢下线。
- 登录态是 12 小时滑动过期的 Bearer token，存在内存里 —— **服务重启后所有人要重新登录**，学生数据不受影响。
- 密码用 PBKDF2-HMAC-SHA256（12 万次迭代、随机盐）存储，不引入任何第三方库。

> owner 账号不允许删除，也不能通过接口新建第二个。要换 owner 只能直接改 `data.json` 里的 `role` 字段后重启。

## 学生入口

每个老师的学生入口都不一样，格式是：

```
https://<前端域名>/student.html?t=<base64url(老师账号名)>
```

- 老师登录看板后，左侧二维码就是这个地址，学生扫谁的码就进谁的房间。
- `t` 只是命名空间，不是凭据：服务端解出账号名后会校验账号是否存在，不存在直接 `404 unknown_teacher`，学生端显示「二维码无效」。
- 不带 `t` 打开学生页会直接提示「请扫描老师提供的二维码」，不渲染签到表单。

## 读数练习的一轮

- 老师在左侧「本堂课读数题数」选题量（5 / 10 / 15 / 20，或 `0` = 不限题数自由练习），默认 **5 题**；保存后学生端下一轮就按新题量走。
- 学生端顶部显示「第 N / M 题」，答满一轮进入结算卡片：本轮题数、答对数、正确率、错因汇总，以及「再来一轮」。
- **答错才给标准读数步骤**：答题前「看读数步骤」按钮和步骤区都是收起的；答对只给答对反馈；答错才展开步骤（还能自己收起）。
- 只有做完一轮才算这一个模块完成，才上报 `progress.read`——防止学生答一题就显示完成。
- 老师看板的签到墙上，有错题的学生直接显示「错 N 题 · 主要错因」，点开是该生七类错因完整个数。

## 后端

```bash
docker compose up -d
docker compose logs -f
```

或者不用 Docker：

```bash
go build -o server .
./server -addr :8000
```

启动后终端会打印：

```
[课堂] 内径百分表实训 · 课堂 API
[课堂] 监听地址   :8000
[课堂] 数据文件   /data/data.json
[课堂] 访问地址   http://<服务器地址>:8000
[课堂] CORS       *（允许任意来源；鉴权走 Authorization 头，不靠 Cookie）
[课堂] 账号体系   管理员 "admin"；每个老师账号有自己的房间和学生入口
```

## 前端

`frontend/` 是纯静态目录，没有构建步骤：

```
frontend/
├── index.html      教师端看板（登录 + 二维码 + 实时数据）
├── admin.html      用户管理（管理员）
├── student.html    学生端（扫码进来就是这个）
├── config.js       API 地址，换后端域名只改这个文件
└── static/qrcode.js
```

改 `frontend/config.js` 的 `apiBase` 为你自己的 API 域名，然后丢到 EdgeOne Pages：

1. 新建项目 → 导入本仓库
2. **构建命令留空**，**输出目录填 `frontend`**
3. 绑定域名，HTTPS 自动

## 环境变量

| 变量 | 默认 | 说明 |
|---|---|---|
| `ADDR` | `:8000` | 监听地址（也可用 `-addr`） |
| `DATA_FILE` | `data.json` | 数据文件（容器里 `/data/data.json`） |
| `ADMIN_USER` | `admin` | 初始管理员用户名，仅首次启动（账号表为空）时生效 |
| `ADMIN_PASSWORD` | 见 `main.go` | 初始管理员密码，仅首次启动生效 |
| `CORS_ORIGINS` | `*` | 允许的前端来源，逗号分隔。稳定后可收紧成 `https://class.mcxiaochen.top` |

`CLASS_TOKEN` 已废弃，设置了也会被忽略。

## 接口

| 方法 | 路径 | 鉴权 | 说明 |
|---|---|---|---|
| POST | `/api/auth/login` | 无 | `{username,password}` → `{token,...}` |
| GET | `/api/auth/me` | Bearer | 校验会话 |
| POST | `/api/auth/logout` | Bearer | 注销当前 token |
| POST | `/api/auth/password` | Bearer | `{old_password,new_password}` |
| GET | `/api/users` | Bearer+owner/admin | 账号列表（不含哈希） |
| POST | `/api/users` | Bearer+owner/admin | `{username,password,role}`；owner 可建 admin/user，admin 只能建 user |
| POST | `/api/users/delete` | Bearer+owner/admin | `{username}`；不能删自己、不能删 owner，admin 只能删 user |
| POST | `/api/users/password` | Bearer+owner/admin | `{username,password}` 重置他人密码，目标会被踢下线 |
| GET | `/api/board` | Bearer | 只看自己的房间，含 `read_target` 和每个学生的 `wrong`/`reasons` |
| GET | `/api/export.csv` | Bearer | 只导自己的房间，带 UTF-8 BOM |
| POST | `/api/reset` | Bearer | 只清自己的房间（保留题量配置） |
| POST | `/api/settings` | Bearer | `{read_target}` 本堂课读数题量：`0` 不限，其它为每轮题数（默认 5） |
| POST | `/api/login` | 无 | 学生签到：`{teacher,cls,no,name}`，返回 `sid` 与当前 `read_target` |
| POST | `/api/report` | 无 | 学生上报：`{teacher,sid,progress,read,reasons}`，回传当前 `read_target` |
| GET | `/api/ping` | 无 | 连通性探测 |
| GET | `/healthz` | 无 | 容器健康检查 |

错误码：`unauthorized` 401 / `bad_credentials` 401 / `forbidden` 403 / `unknown_teacher` 404 / `unknown_sid` 404 / `conflict` 409 / `rate_limited` 429 / `storage` 500 / `cannot_delete_owner` 400 / `cannot_delete_self` 400。

登录失败按用户名限流：5 分钟内错 10 次返回 429。

## 数据

- 全部状态在 `DATA_FILE`，单文件 JSON（`version: 4` = 三级角色账号表 + 房间表 + 每房间 `read_target`），写入走「临时文件 + rename」原子替换，每次覆盖前留一份 `.bak`。
- **写入是异步合并的**：学生签到 / 上报只在锁里改内存并置 dirty，后台每 500ms 合并落盘一次（深拷贝快照在锁内，序列化和磁盘 I/O 在锁外）。50~100 人同时提交不会互相排队等磁盘。进程收到退出信号时先 `Shutdown` 再 flush，最后这几百毫秒的数据不会丢。
- 账号类低频操作（建号、删号、改密码、清空、改题量）仍然同步落盘，接口返回即代表已写盘。
- 文件损坏时**服务拒绝启动并报错**，不会静默清空。
- 自动迁移：v1（扁平学生表）→ 学生归到 `admin` 房间；v2（`is_admin` 两档）→ 原管理员升成 `owner`，其余变 `user`；v3 → 每个房间补默认题量 5（老文件没有这个字段，不会被误当成「不限」）。
- 换班上课：老师点「清空本堂课数据」，只清自己房间。学生端会提示重新签到，本机进度保留并自动补传。
- 备份：`docker run --rm -v bore-gauge-class_class-data:/d -v $PWD:/b alpine cp /d/data.json /b/`

## 镜像

GitHub Actions 跑 `go vet` + `go test -race` + 构建镜像，推送到 `ghcr.io/mcxiaochenn/bore-gauge-class`。

> `-race` 需要 cgo。本地是 Windows 且没装 gcc，所以并发 race 验证放在 CI（ubuntu 自带 gcc）里跑；本地跑 `go test ./...` 即可。

GHCR 的包**默认私有**，第一次要去 `Settings → Packages` 把可见性改成 Public。

## 相对原版（老师的 Python 版）改了什么

| 问题 | 处理 |
|---|---|
| 一个全局口令，所有人共用一份数据 | 账号体系 + 每个老师一个房间，数据完全隔离 |
| 二维码取本机网卡 IP，装了代理/虚拟网卡就指向学生打不开的地址 | 后端不再猜 IP，二维码 = 老师打开的那个静态站地址 + `?t=账号` |
| 打印 emoji，输出被重定向时 `UnicodeEncodeError` 退出 | 日志全中文无 emoji |
| 教师端点「清空」后学生端还显示已签到，上报 404 被静默吞掉 | 返回 `unknown_sid`，学生端回签到页并保留进度 |
| 空课堂时看板崩（`students` 序列化成 `null`） | 接口固定返回 `[]`，前端也兜底 |
| 同班同名合并、换人后进度串味 | 加选填「学号」；学生端加「换人 / 退出」 |
| 看板/导出/清空无鉴权 | Bearer token + 管理员权限 |
| 结构认知里「表杆」被手柄盖住点不中 | 一整层透明命中区，七块互不重叠 |
| 服务端那套纯 Python 二维码编码器没被调用、容量表还算错 | 删掉，前端 `qrcode.js` 生成 |
| 错因图只画 6 类 | 七类全画 |

教学内容（七部件、七步调零、顺减逆加的方向约定）没动。

## 安全

已经做的：

| 面 | 措施 |
|---|---|
| XSS | 所有用户数据进 DOM 一律走 `esc()`（`& < > " '` 全转义），不拼裸 HTML；服务端不渲染任何页面，只有 JSON，没有模板注入面 |
| CSV 公式注入 | 导出时以 `= + - @ \t` 开头的单元格前面加 `'` 强制成文本，避免老师用 Excel 打开就执行学生填的公式 |
| 口令 | PBKDF2-HMAC-SHA256，12 万次迭代 + 每账号随机盐；登录失败按用户名限流（5 分钟 10 次） |
| 会话 | 32 字节随机 Bearer token，内存存储，12 小时滑动过期；改密码/被重置/被删号都会立刻踢线 |
| CSRF | 不用 Cookie，凭据走 `Authorization` 头，跨站请求带不上，天然免疫 |
| 输入 | 姓名/班级/学号截断到固定长度并清掉控制字符；请求体限 64KB；口令超过 128 字节直接拒绝 |
| 响应头 | `X-Content-Type-Options: nosniff`、`X-Frame-Options: DENY`、`Referrer-Policy: no-referrer` |
| 攻击面 | 没有文件服务（无路径穿越）、没有 SQL、没有模板引擎、没有反序列化 |

部署方要做的事：

1. **收紧 CORS**。默认 `*` 只是方便调试，上线后设成自己的前端域名：
   `CORS_ORIGINS=https://class.mcxiaochen.top`
2. **前面挂 HTTPS**，后端本身不处理证书。
3. **在 CDN 侧补 HTML 的响应头**（EdgeOne 的响应头配置，或反向代理里加）：

```
X-Content-Type-Options: nosniff
X-Frame-Options: DENY
Referrer-Policy: no-referrer
Content-Security-Policy: default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self' https://class-api.mcxiaochen.top; frame-ancestors 'none'; base-uri 'none'
```

> CSP 里有 `'unsafe-inline'` 是因为页面用的是内联脚本，改造成本不值当。它的价值在于锁死 `connect-src` 和 `img-src`：万一真出了 XSS，脚本也把数据发不出去。

已知残余风险（都是设计取舍，不是漏洞）：

- **成绩由学生端上报**，改分只需要改前端逻辑；这套按课堂练习做，不当考试计分。
- `/api/login`、`/api/report` 是公开接口，知道老师账号名就能往对应房间灌数据。CORS 只能挡浏览器，`curl` 挡不住 —— 这是"扫码即签"的固有代价。真需要防，得改成老师发一次性签到码。
- 会话存在内存里，服务重启所有人要重新登录。
- 没有操作审计日志。

## 已知限制

- **成绩是学生端上报的**，服务端只做「只增不减」的合并。控制台发个请求就能改分。这套按课堂练习设计，不当考试计分。
- 单机内存 + 单文件，没有副本；容器删了数据就没了，记得备份 `data` 卷。
- 后端不处理 HTTPS，前面挂 Caddy / Nginx / EdgeOne。
- 在线人数按「120 秒内有上报」算，学生锁屏会掉线。
- 不支持账号改名（改名会让已经发出去的二维码失效）。

## 目录

```
main.go              启动、配置、种子管理员、优雅退出
api.go               路由、CORS、鉴权、handler
auth.go              PBKDF2、会话、登录限流、账号编码
store.go             数据模型、持久化、房间聚合、CSV
*_test.go            单元 + HTTP 接口测试
frontend/            静态前端（部署到 EdgeOne）
Dockerfile           两阶段构建，alpine + 非 root
docker-compose.yml   8000 端口 + class-data 卷
```
