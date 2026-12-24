# 刑风网盘 XingFeng Pan

> 单二进制内网网盘 · 自建私有云盘 · 局域网文件服务器
> Single-binary self-hosted cloud storage & file server for your LAN.

Go + Vue 3 + SQLite，无 CGO 依赖，编译一次扔到服务器即可运行。适合家用 NAS、家庭服务器或公司内网的自建网盘方案：下载一个可执行文件，指向硬盘目录，即得完整的网页端网盘 + WebDAV 挂载。

## 功能

- **文件管理**：目录浏览、排序、分页、模糊搜索（按类型过滤）、重命名、移动、复制、新建文件夹
- **上传**：普通上传、大文件分片上传（断点续传、状态查询）、MD5 秒传（同目录同内容去重）；实时进度与速度，完成/失败/重复跳过结果保留到手动清除
- **下载**：Range 断点续传、文件夹 ZIP 打包下载
- **在线预览**：图片/视频缩略图（视频缩略图依赖 ffmpeg）、视频流式播放与转码、损坏视频修复
- **私有视频库**支持跨目录浏览，按时长、大小和文件修改时间筛选，批量加标签或收藏。时长可手动补齐，多帧速览按需生成。探测和抽帧共用一个处理槽，依赖服务器本地 ffmpeg 和 ffprobe。
- **回收站**：删除先进回收站，支持恢复 / 彻底删除 / 清空，30 天自动清理；磁盘上已被外部删除的“幽灵记录”可直接清除
- **WebDAV**：挂载为本地磁盘 / 第三方客户端直接读写
- **管理面板**：仪表盘（磁盘用量、文件统计）、缩略图失败重试、日志查看、在线修改配置
- **自同步**：启动全量扫描 + fsnotify 实时监听，磁盘与数据库保持一致，支持外部直接改动文件

## 技术栈

| 层 | 选型 |
|---|---|
| 后端 | Go（标准库 + gorilla/mux + fsnotify） |
| 数据库 | SQLite（modernc.org/sqlite，纯 Go 无 CGO，单文件零运维） |
| 前端 | Vue 3 + Element Plus + Vite，`go:embed` 打进二进制 |
| 可选依赖 | ffmpeg（视频缩略图 / 转码 / 修复；无 ffmpeg 时其余功能正常） |

## 快速开始

1. 下载或编译得到可执行文件（Linux/Windows 均可），放到任意目录
2. 首次运行自动生成 `config.yaml`，修改 `mount_path` 指向你的存储目录
3. 再次启动，浏览器访问 `http://内网IP:8080`

WebDAV 地址：`http://内网IP:8080/dav`（账号密码见 `config.yaml` 的 `webdav_user` / `webdav_pass`）

## 相似视频与电脑算力

新版服务器继续使用原挂载目录。Windows 电脑在内网主动连接服务器，处理完后回写预览图、时间戳和画面指纹。

1. 网页免登录时，服务器的 `auth_token` 留空，网盘仅供可信内网访问。在 Windows 上运行 `.\pan.exe worker-token | Set-Content -Encoding ascii .\worker-token.txt` 生成独立令牌。把同一值写入服务器 `config.yaml` 的 `worker_token`，然后重启服务器。
2. 在电脑上准备 `ffmpeg` 和 `ffprobe`。启动电脑工作端，将示例地址换成实际网盘地址。

   ```powershell
   .\pan.exe worker -server http://192.168.1.10:8080 -token-file .\worker-token.txt
   ```

3. 打开「视频库 → 相似视频」并点「扫描全库」。关掉网页仍可处理。暂停会停止领取新任务，已经领取的任务可以完成。电脑断开时，租约到期的任务可以重新领取。后续点击「扫描新增和变化的视频」，复用未变化的指纹、匹配结果和比较进度；新增视频与已有视频及本轮其他新增视频匹配，只有变化文件涉及的结果会失效。没有变化时无需电脑重新计算，重启服务器后缓存仍保留。
4. 在匹配候选中查看同源分组、对照全部版本并保存「保留 / 忽略」标记。组内「批量回收」或对照窗口「选择并批量回收」支持勾选多份，一次确认后移入回收站，未勾选的版本保留。服务端在移动前校验全部候选与文件版本；磁盘操作出现部分失败时逐项显示结果，可从回收站恢复成功项。多帧速览在电脑 CPU 工作槽在线时也可交给电脑。

- 新增视频进入网盘目录后由现有文件监听更新目录索引；相似视频的计算仍由网页按钮触发。缓存依据文件 UUID、大小和纳秒修改时间识别版本，不会自动回收候选视频。

- 「相似视频 → 电脑资源」可以随时调整 CPU 和 GPU 的并发上限。工作端根据 CPU 负载、可用内存、显存和显卡利用率领取新任务。降低并发上限时，已领取的任务继续运行。GPU 需要 NVIDIA 硬解支持，硬解失败的文件会回到 CPU。
- Windows 工作端及 FFmpeg 子进程共享提交内存的硬上限。默认按电脑总内存的四分之一设定，范围为 768–8192 MiB，可通过 `-memory-mib` 指定。服务器不限制原片的读取速率，电脑直接流式读取，树莓派可用空间低于默认 1 GiB 时暂停领单。
- 指纹索引数据库上限 128 MiB，指纹数据上限 48 MiB。多帧图缓存最多 256 张，图像数据合计最多 32 MiB。首次扫描需要读取原片。采样候选对明显裁切、镜像、变速和短重合片段可能漏检，结果以对照为准。

## 构建

后端（仓库内已含构建好的 `frontend/dist`，可直接编译）：

```bash
cd app
go build -ldflags='-s -w' -o pan .
```

交叉编译（例：在 Windows 上编译 Linux/arm64 服务器版本）：

```bash
$env:GOOS='linux'; $env:GOARCH='arm64'
go build -ldflags='-s -w' -o pan .
```

前端（仅改动前端时需要重新构建，产物在 `frontend/dist`）：

```bash
cd app/frontend
npm install
npm run build
```

运行测试：

```bash
cd app
go test ./...
```

前端上传与缓存回归测试：

```bash
cd app/frontend
npm test
# 浏览器验证（需 Python Playwright 和 Chromium，先运行 npm run build）
python tests/upload_browser_test.py
```

## 配置说明

| 字段 | 说明 |
|---|---|
| `port` | HTTP 服务端口，默认 8080 |
| `mount_path` | 网盘文件实际存储目录 |
| `webdav_user` / `webdav_pass` | WebDAV 账号密码（密码支持 bcrypt 哈希） |
| `ffmpeg_path` | ffmpeg 可执行文件路径，默认取 PATH |
| `auth_token` | API 直连令牌，留空不启用 |

完整示例见 [app/config.example.yaml](app/config.example.yaml)。

## 安全提示

本项目定位**内网自用**，未做 HTTPS / 防暴力破解等公网级防护：

- 首次部署务必修改 WebDAV 默认密码（`admin123`）
- 请勿直接暴露到公网；如需外网访问，建议套反代 + TLS + 访问控制

## 目录结构

```
app/            后端源码
  frontend/     Vue 3 前端源码（dist/ 为构建产物，嵌入二进制）
  config.example.yaml
test_files/     本地开发测试挂载目录（不入库）
data/           运行时自动生成：数据库 / 日志 / 缩略图缓存
```

## License

[MIT](LICENSE)
