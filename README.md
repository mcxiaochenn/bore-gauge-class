# 内径百分表实训 · 课堂系统（Go 版）

老师投影二维码，学生手机扫码签到，完成「结构认知 / 模拟调零 / 表盘读数」三个模块，进度和成绩实时同步到教师大屏，可一键导出成绩 CSV。

后端 Go 单二进制（标准库，零第三方依赖），前端两个 HTML 用 `go:embed` 打进二进制里，**部署时只需要一个文件 + 一个数据目录**，可以直接跑容器，也可以直接放在服务器上跑。

> 前端页面沿用原项目（老师给的 Python 版）的视觉与教学内容，做了下面「修了什么」里列出的改动；后端完全重写。

## 快速开始

### 用 Docker（推荐）

```bash
docker compose up -d
docker compose logs -f        # 这里会打印课堂口令和教师端地址
```

或者自己构建：

```bash
docker build -t bore-gauge-class .
docker run -d --name bore-gauge-class \
  -p 8000:8000 \
  -e CLASS_TOKEN=K7M2QP \
  -v $PWD/data:/data \
  bore-gauge-class
```

### 不用 Docker

```bash
go build -o server .     # 需要 Go 1.24+
./server -addr :8000
```

启动后终端会打印：

```
[课堂] 教师端     http://<服务器地址>:8000/?k=K7M2QP
[课堂] 学生端     http://<服务器地址>:8000/student
[课堂] 课堂口令   K7M2QP   （教师端用；学生端不需要）
```

- **老师**用带 `?k=` 的那个地址打开大屏页面，二维码就是学生要扫的链接。
- **学生**扫码进 `/student`，填班级、学号（选填）、姓名即可签到，不需要口令。

## 环境变量

| 变量 | 默认 | 说明 |
|---|---|---|
| `ADDR` | `:8000` | 监听地址（也可以用 `-addr` 参数） |
| `DATA_FILE` | `data.json` | 数据文件路径（容器里是 `/data/data.json`） |
| `CLASS_TOKEN` | 每次启动随机生成 | 教师端接口口令；固定值方便重启后不用重新输入 |
| `PUBLIC_BASE_URL` | 空 | 二维码指向的地址。空 = 用老师当前浏览器的地址，一般不用设 |

## 接口

| 方法 | 路径 | 鉴权 | 说明 |
|---|---|---|---|
| GET | `/` | 否 | 教师端页面 |
| GET | `/student` | 否 | 学生端页面 |
| GET | `/api/ping` | 否 | 学生端连通性探测 |
| POST | `/api/login` | 否 | 签到，返回 `sid` |
| POST | `/api/report` | 否 | 上报进度与成绩（按 `sid`） |
| GET | `/api/board` | 口令 | 看板数据 |
| GET | `/api/export.csv` | 口令（`?k=` 或 `X-Class-Token`） | 导出成绩，带 BOM |
| POST | `/api/reset` | 口令 | 清空本堂课数据 |
| GET | `/healthz` | 否 | 容器健康检查 |

## 数据

- 全部状态在 `DATA_FILE` 里，单文件 JSON，写入走「临时文件 + rename」原子替换，每次覆盖前留一份 `.bak`。
- 文件损坏时**服务会拒绝启动并报错**，而不是静默清空（原版会静默丢数据）。
- 换班上课：点教师端「清空本堂课数据」。学生端会收到提示并回到签到页，本机进度还在，重新签到后自动补传。
- 容器默认用命名卷 `class-data`（容器以 uid 10001 运行，命名卷权限由镜像初始化，开箱即用）。想直接看到 `data.json` 就把 compose 里的挂载改成 `./data:/data`，并先 `mkdir data && sudo chown 10001 data`。
- 备份：`docker run --rm -v bore-gauge-class_class-data:/d -v $PWD:/b alpine cp /d/data.json /b/`

## 修了什么

原版（Python）在真实课堂里会踩的坑，这一版处理掉的：

| 问题 | 处理 |
|---|---|
| 二维码地址取本机网卡 IP，装了代理/虚拟网卡（Clash、Tailscale、VMware、Hyper-V）就指向一个学生打不开的 `198.18.x.x` | 服务端不再猜 IP，二维码固定用老师浏览器当前地址；只有显式配 `PUBLIC_BASE_URL` 才覆盖。用 localhost 打开时页面会显著警告 |
| 打印 emoji，输出被重定向时 `UnicodeEncodeError` 直接退出 | 日志全中文无 emoji，纯 Go 写 stdout |
| 教师端点「清空」后，学生端还显示已签到，之后所有上报 404 被静默吞掉，看板从此空白 | 服务端返回 `unknown_sid`，学生端自动清 `sid` 并回签到页，进度保留、签到后补传 |
| 同班同名学生被合并成一个人；同一手机换人后进度串味 | 增加选填「学号」，身份按「班级+学号」优先匹配；学生端加「换人 / 退出」 |
| 教师端接口无鉴权，公网部署等于把全班名单和成绩挂出去，谁都能清空数据 | 看板/导出/清空要课堂口令 |
| 结构认知里「表杆」的点击区被「隔热手柄」压住，手机点不中，卡在 6/7 | 改成一整层透明命中区，七块互不重叠 |
| 服务端那套纯 Python 二维码编码器从来没被调用，而且容量表算错，生成的码扫不出来 | 直接删掉，二维码由前端 `qrcode.js` 生成 |
| 错因图只画 6 类（文档写 7 类） | 七类全画，按次数排序 |

## 已知限制

- **成绩是学生端上报的**，服务端只做「只增不减」的合并。想改分的人在浏览器控制台发一个请求就能改，这套系统按「课堂练习」设计，不当作考试计分。
- 数据在单机内存 + 单文件里，没做多副本；容器删了数据就没了，记得备份 `data` 目录。
- 没做 HTTPS。公网部署请放在 Caddy / Nginx / Cloudflare 后面，并把 `PUBLIC_BASE_URL` 设成那个 https 地址。
- 在线人数按「120 秒内有上报」算，学生锁屏后会掉线，属于预期行为。

## 目录

```
main.go        启动、配置、优雅退出
api.go         路由、口令校验、handler
store.go       数据模型、持久化、看板聚合、CSV
web/           teacher.html / student.html / static/qrcode.js（go:embed 打包）
```
