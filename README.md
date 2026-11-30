# 内径百分表实训 · 课堂系统

老师投影二维码，学生手机扫码签到，完成「结构认知 / 模拟调零 / 表盘读数」三个模块，进度和成绩实时同步到教师大屏，可一键导出成绩 CSV。

前后端分离：**前端是纯静态页面**（丢 EdgeOne / 任意 CDN），**后端是 Go 单二进制**（跑 Docker，只提供 JSON API）。

```
   学生手机 / 教师大屏
          │
          ▼
   ┌──────────────┐        跨域 XHR        ┌────────────────────┐
   │   EdgeOne    │ ────────────────────► │  Go API（Docker）   │
   │ index.html   │   X-Class-Token 鉴权   │  /api/login         │
   │ student.html │ ◄──────────────────── │  /api/report        │
   │ config.js    │        JSON           │  /api/board  …      │
   └──────────────┘                       └─────────┬──────────┘
                                                    ▼
                                              data.json（卷）
```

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

启动后终端会打印课堂口令和接口地址：

```
[课堂] 内径百分表实训 · 课堂 API
[课堂] 监听地址   :8000
[课堂] 数据文件   /data/data.json
[课堂] 访问地址   http://<服务器地址>:8000
[课堂] 课堂口令   K7M2QP   （教师端接口用；学生端不需要）
[课堂] CORS       *（允许任意来源；鉴权靠课堂口令，不靠 Cookie）
```

后端不提供页面，访问根路径只会返回一行 JSON 提示。页面由前端静态托管。

## 前端

`frontend/` 是纯静态目录，没有任何构建步骤：

```
frontend/
├── index.html      教师端看板（大屏）
├── student.html    学生端（扫码进来就是这个）
├── config.js       API 地址，换后端域名只改这个文件
└── static/qrcode.js
```

改 `frontend/config.js` 里的 `apiBase` 为你自己的 API 域名：

```js
window.__CONFIG__ = {
  apiBase: 'https://class-api.mcxiaochen.top'
};
```

文件里已经写了本地判断：用 `localhost` / `127.0.0.1` / 双击打开时自动连 `http://127.0.0.1:8000`，只有走域名时才用上面那个地址。所以本地联调不用改文件。

### 部署到 EdgeOne Pages

1. EdgeOne 控制台 → Pages → 新建项目 → 导入 GitHub 仓库 `mcxiaochenn/bore-gauge-class`
2. **构建命令留空**，**输出目录填 `frontend`**
3. 绑定域名（例如 `class.mcxiaochen.top`），HTTPS 自动
4. 把 `config.js` 的 `apiBase` 改成的 API 域名，推一次

> 静态托管没有路径重写，所以学生端地址是 `https://你的域名/student.html`，不是 `/student`。二维码会自动指向这个地址。

### 本地联调

直接双击 `index.html` 是 `file://`，浏览器会拦跨域请求，二维码也生成不了。起个静态服务器：

```bash
python -m http.server 8080 --directory frontend
# 打开 http://127.0.0.1:8080/?k=<课堂口令>
```

## 环境变量

| 变量 | 默认 | 说明 |
|---|---|---|
| `ADDR` | `:8000` | 监听地址（也可用 `-addr`） |
| `DATA_FILE` | `data.json` | 数据文件（容器里 `/data/data.json`） |
| `CLASS_TOKEN` | 每次启动随机 | 课堂口令；固定下来重启后老师不用重输 |
| `CORS_ORIGINS` | `*` | 允许的前端来源，逗号分隔。稳定后可收紧成 `https://class.mcxiaochen.top` |

## 接口

| 方法 | 路径 | 鉴权 | 说明 |
|---|---|---|---|
| GET | `/api/ping` | 否 | 学生端连通性探测 |
| POST | `/api/login` | 否 | 签到：`{cls,no,name}` → `{sid}` |
| POST | `/api/report` | 否 | 上报进度与成绩（按 `sid`） |
| GET | `/api/board` | 口令 | 看板数据 |
| GET | `/api/export.csv` | 口令（`?k=` 或 `X-Class-Token`） | 导出成绩，带 UTF-8 BOM |
| POST | `/api/reset` | 口令 | 清空本堂课数据 |
| GET | `/healthz` | 否 | 容器健康检查 |

跨域：不用 Cookie，口令走 `X-Class-Token` 请求头，所以 `CORS_ORIGINS=*` 不构成越权；真正拦人的是口令。

## 数据

- 全部状态在 `DATA_FILE` 里，单文件 JSON，写入走「临时文件 + rename」原子替换，每次覆盖前留一份 `.bak`。
- 文件损坏时**服务拒绝启动并报错**，不会静默清空。
- 换班上课：点教师端「清空本堂课数据」。学生端会收到提示并回到签到页，本机进度还在，重新签到后自动补传。
- 容器默认用命名卷 `class-data`（容器以 uid 10001 运行，命名卷权限由镜像初始化）。想直接看 `data.json` 就把 compose 里的挂载改成 `./data:/data`，先 `mkdir data && sudo chown 10001 data`。
- 备份：`docker run --rm -v bore-gauge-class_class-data:/d -v $PWD:/b alpine cp /d/data.json /b/`

## 镜像

GitHub Actions 会构建并推送到 `ghcr.io/mcxiaochenn/bore-gauge-class`。

GHCR 的包**默认是私有的**，第一次要去 `Settings → Packages` 里把可见性改成 Public，否则服务器上 `docker pull` 还要 `docker login`。

## 相对原版（老师的 Python 版）改了什么

原版是单文件 Python 服务，页面和服务同源。这里重写了后端、把页面拆出来，并修掉上课会翻车的坑：

| 问题 | 处理 |
|---|---|
| 二维码取本机网卡 IP，装了代理/虚拟网卡（Clash、Tailscale、VMware）就指向学生打不开的 `198.18.x.x` | 后端不再猜 IP。二维码 = 老师当前打开的这个静态站地址 |
| 打印 emoji，输出被重定向时 `UnicodeEncodeError` 直接退出 | 日志全中文无 emoji |
| 教师端点「清空」后，学生端还显示已签到，之后上报全 404 被静默吞掉，看板从此空白 | 服务端回 `unknown_sid`，学生端自动回签到页并保留本机进度，重新签到后补传 |
| 空课堂时看板直接崩（`students` 序列化成 `null`） | 接口固定返回 `[]`，前端也做了兜底 |
| 同班同名被合并成一个人；同一手机换人后进度串味 | 增加选填「学号」；学生端加「换人 / 退出」 |
| 看板/导出/清空无鉴权，公网部署等于裸奔 | 这三个接口要课堂口令 |
| 结构认知里「表杆」被手柄盖住点不中，卡 6/7 | 改成一整层透明命中区，七块互不重叠 |
| 服务端那套纯 Python 二维码编码器从没被调用，容量表还算错 | 删掉，二维码由前端 `qrcode.js` 生成 |
| 错因图只画 6 类（文档写 7 类） | 七类全画 |

教学内容（七部件、七步调零、顺减逆加的方向约定）沿用原版，没有改动。

## 已知限制

- **成绩是学生端上报的**，服务端只做「只增不减」的合并。想改分的人在控制台发个请求就能改。这套按课堂练习设计，不当作考试计分。
- 单机内存 + 单文件，没有副本；容器删了数据就没了，记得备份 `data` 卷。
- 后端不处理 HTTPS，前面得挂 Caddy / Nginx / EdgeOne。
- 在线人数按「120 秒内有上报」算，学生锁屏会掉线，属于预期行为。

## 目录

```
main.go              启动、配置、优雅退出
api.go               路由、CORS、口令校验、handler
store.go             数据模型、持久化、看板聚合、CSV
frontend/            静态前端（部署到 EdgeOne）
Dockerfile           两阶段构建，alpine + 非 root
docker-compose.yml   8000 端口 + class-data 卷
```
