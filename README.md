# R1 FrontScreen

海康威视 R1 / R1X 机器正面有一块 376×960 的小触摸屏，平时基本只显示品牌 Logo。这个工具把它变成一块能看能点的信息屏：三页数据（环境 / 详情 / 系统），外加一个手机电脑都能打开的网页面板，用来调亮度、风扇和告警。

一句话：**让那块小屏真正有用**——随时看一眼机器状态，不用开电脑。

**能装的机器只有海康 R1 / R1X**（Intel N100）。程序用 KMS/DRM 直接画在机器内置的那块 376×960 小屏上，背光和风扇读的也是这台机器自己的节点。普通电脑、群晖、威联通装了也点不亮，因为它们没有这块屏。

装法有两条：走飞牛应用中心（或下载 fpk 手动装）不用碰命令行；走 `install.sh` 才需要 SSH 和 `sudo`。机型对得上就直接看 [部署方式](#部署方式)，不用装 Go，也不用编译。

> 本项目基于 [lemon6515/r1-toolbox-go](https://github.com/lemon6515/r1-toolbox-go) 增强 fork，遵循上游 **GPL-3.0 + Commons Clause** 许可证，感谢上游作者的开源工作。

## 界面预览

### 三页信息屏（当前）

| 环境（主屏） | 详情 | 系统 |
|:---:|:---:|:---:|
| ![环境](docs/screenshots/env.png?v=109) | ![详情](docs/screenshots/detail.png?v=109) | ![系统](docs/screenshots/system.png?v=109) |

*三页左右滑动。首屏放 CPU 60 秒曲线，每核明细在详情页。读数与进度条共用一套阈值色：低于 50% 淡蓝，50% 以上沙金，80% 以上珊瑚。图由 `cmd/preview` 在真机上采样渲染，不是截屏；截图已脱敏：卷名用「数据盘」，内网地址用 `192.168.1.10`、公网用 RFC 5737 文档地址。*

管理面板（`http://<设备IP>:8080`，浅色 / 深色两套）：

| 浅色 | 深色 |
|:---:|:---:|
| ![面板浅色](docs/screenshots/panel-light.png?v=109) | ![面板深色](docs/screenshots/panel-dark.png?v=109) |

*面板负责这块屏的一切：实时预览、页面显隐与顺序、亮度和开关屏、风扇曲线与 PWM 映射、灯效、显示设置、告警（可一键关闭）与 Bark 推送、24 小时历史、容器列表与日志、磁盘占用、硬件扫描。不做容器编排，也不替代 fnOS 自带的系统管理。屏幕有异常时顶部会出现一条横幅，平时不显示，没有横幅就代表一切正常。面板两列布局，窄屏自动单列。图中存储卡的大文件列表含私人文件名，公开图里换成了说明文字，其余都是真机实况。*

<details>
<summary><b>天气图标全集（8 种）</b></summary>

| 晴 | 多云 | 雨 | 雪 | 雾 | 雷雨 | 阴 | 夜 |
|:---:|:---:|:---:|:---:|:---:|:---:|:---:|:---:|
| ![sun](docs/screenshots/weather-icons.png) |

上图为 8 种图标合成验收图，用 `preview -wx <类型>` 逐个渲染。图标是全屏唯一允许多色的区域：太阳金、雨蓝、雪白、雾灰蓝、霾土黄、闪电金。夜间的月与星保持中性银白。

</details>

## 最近更新：v1.0.9

最近几个版本做了两类事：**告警和自动关屏改得更好用**，以及修掉几个「装完看着正常、用起来不对劲」的坑。

| 更新点 | 你会看到什么 | 怎么用 / 要注意 |
|---|---|---|
| **告警总开关** | 面板「告警」卡顶部多了一个开关 | 点一下就能关。关掉后不再弹横幅、不再推手机，阈值和 Bark 地址会被一并清空；历史记录仍然能看，但只是只读的 |
| **自动关屏按分钟** | 原来的「秒数输入框」变成「永不关闭 / 指定分钟」 | 选「永不关闭」就常亮；选「指定分钟」可填 1–120，旁边有 5 / 15 / 30 / 60 快捷按钮。**改完立即生效**，不用再点应用 |
| **点亮屏幕能亮住了** | 面板点「点亮屏幕」后屏幕稳定亮着，不会一点就灭 | 修的是点亮后没刷新空闲计时、被立刻判超时关屏的问题 |
| **后台免登录** | 打开 `http://设备IP:8080` 直接进面板，不再问令牌 | 内网即开即用。想加密码就改配置里的 `web.auth`，见 [Web 控制面板](#web-控制面板) |
| **屏幕能滑了** | 之前点不动、滑不动的机器恢复正常 | 不用操作，装完就好 |
| **亮度能调了** | 系统页亮度不再是 0%，滑条有反应 | 不用操作，装完就好 |
| **不再无故重启** | 屏幕不会隔十几秒黑一下又亮 | 修的是 Docker 读不到时程序崩溃的问题 |

> **升级提示**：从 1.0.2 或更早版本升级，配置会自动保留，亮度、风扇曲线、告警阈值都不用重设。
> 从 1.0.3 升上来的人注意：1.0.3 有个「装完后台打不开」的 bug，1.0.4 已修，请直接升到 1.0.9。

## 硬件与系统要求

- 海康威视 R1 或 R1X NAS。程序走 KMS/DRM，需要背光 sysfs 和风扇 hwmon，**无法在普通电脑上运行**
- 飞牛 fnOS，或 Debian / Ubuntu 系发行版
- 装预编译包不需要 Go；从源码编译需要 Go 1.19+

### 字体

两族分开渲染，各自探测，互不影响：

| 用途 | 字体 | 来源 |
|---|---|---|
| 数字 / 拉丁 | IBM Plex Sans（Thin / Light / Bold） | 嵌在程序里，首次启动解到 `/tmp/r1-toolbox-fonts/`，不用自己装 |
| 中文 | Noto Sans CJK → 文泉驿微米黑 → 文泉驿正黑 → Droid | 探测系统字体，取第一个能打开的 |

数字必须等宽。之前的 Cantarell 是比例宽度，100px 下 `1` 是 42px、`8` 是 58px，时钟从 `15:31` 换到 `08:05` 会宽出 41px。IBM Plex Sans 十个数码一样宽，而且本来就是给仪器面板设计的。字体按 OFL 1.1 分发，见 `internal/ui/assets/fonts/OFL.txt`。

中文不嵌字体，是因为思源黑体单个字重就有 10MB。想用思源执行 `sudo apt install fonts-noto-cjk` 即可自动生效，没装则退回文泉驿，两种都不影响功能。

## 设计规范（改界面时照这个来）

| 项目 | 规则 |
|---|---|
| **卡片标题** | 18px、卡色实色、与卡内第一行内容同一左基线 |
| **卡名** | 2–4 字对象名，不带修饰词（CPU、内存、磁盘、温度、设备、网络 IP、Docker、控制） |
| **文字色阶** | white（时钟 / 卡标题 / 主机名）> sub（主读数）> dim（标签）> tab（分隔符与页签） |
| **间距** | 只有四档：3（值与单位）、7（并列项）、8（`·` 两侧）、10（斜杠两侧） |
| **卡片配色** | 每卡一个低饱和色相，相邻卡片不同色 |

间距只有四个档位。2026-11-01 之前这里散落着 2 到 10 九个值，同样一件事在不同卡里疏密不一样，单看每张卡都没问题，整屏摆一起就不齐。

## 部署方式

> **两个硬前提**：海康 R1 / R1X、fnOS 或 Debian 系。不满足的话，装完只会得到一个跑起来但点不亮屏幕的进程。

### 方式 A：fpk 应用包（最省事，不用命令行）

去 [Releases](https://github.com/mingyangbest/r1-frontscreen/releases) 下载 `r1-frontscreen-1.0.1.fpk`，在飞牛应用中心的「手动安装」里选中它。SDL2 运行库和中文字体都打在包里，纯净系统也能装。

> 应用中心正在审核，上架后可以直接搜「R1 前置屏」安装。审核期间手动装，效果一样。

装完应用以 `r1-frontscreen` 用户运行，屏幕自动点亮，面板在 `http://<设备IP>:8080`。卸载在应用中心里点，应用目录和 udev 规则会清掉，配置文件保留，重装后沿用。

<details>
<summary>想自己打包？</summary>

```bash
cd deploy/fnos
VERSION=1.0.1 COMMIT=$(git rev-parse --short HEAD) ./build.sh
```

需要飞牛官方 `fnpack` 和 SDL2 开发文件。脚本会收集依赖库和字体，`fnpack build` 出包，约 17 MB。

> 应用中心不接受同版本覆盖：改了内容要先改 `deploy/fnos/manifest` 里的 `version` 再打包，否则装上去的还是旧包。

</details>

### 方式 B：install.sh（需要 SSH）

没有应用中心，或者想用 systemd 自己管的时候走这条。

#### 🚀 第一次装？按这个顺序来

> [!IMPORTANT]
> 第一次接触这个项目，不用先读完整篇 README，按下面 5 步走就行，细节在后面的「一行装完」里。

1. 确认机器：海康 R1 / R1X，系统是 fnOS 或 Debian 系。不是这台机器就先停，装完屏幕也点不亮。
2. 找到 NAS 的局域网 IP，在电脑终端里 SSH 登录（fnOS 需要先开启 SSH 服务）：

   ```bash
   ssh <你的NAS用户名>@<NAS的局域网IP>
   ```

3. 只取安装脚本，两行装完，不用 clone 整个仓库、不用装 Go、不用编译：

   ```bash
   curl -fsSL https://raw.githubusercontent.com/mingyangbest/r1-frontscreen/master/install.sh -o install.sh
   sudo bash install.sh
   ```

   脚本全程不提问，装完会告诉你屏幕和面板地址。

4. 验收两件事：小屏点亮并能左右滑三页；浏览器打开 `http://<NAS的IP>:8080`，直接就能看到面板（默认免登录）。
5. 屏幕没亮先别重装：看 `sudo journalctl -u r1-toolbox -n 50`；GRUB 里有关屏参数时用 `sudo bash install.sh --fix-grub` 后重启；确认看的是机器自带小屏，不是 HDMI。

> [!WARNING]
> 面板是明文 HTTP，只在内网用，不要映射到公网。以后升级重跑一次安装脚本就行，配置不会被覆盖。

#### 一行装完（或只想升级）

```bash
git clone https://github.com/mingyangbest/r1-frontscreen.git
cd r1-frontscreen
sudo ./install.sh
```

只想装一次、不打算改代码的话，用上面第 3 步那两行命令就够了，不必 clone 整个仓库。

脚本取 Release 里的预编译包，不装 Go，不编译，全程不提问：

1. 检查机型、`/dev/fb0`、`/dev/dri/card*`，不对就停下来说清楚原因
2. 只装运行时依赖：`libsdl2-2.0-0`、`libsdl2-ttf-2.0-0`、中文字体、`smartmontools`、`lm-sensors`、`i2c-tools`
3. 下载 `r1-toolbox-linux-amd64` 并校验架构，Release 带 `.sha256` 时一并核对；旧二进制自动备份
4. 已有配置先备份、不覆盖，备份放在 `/var/backups/r1-toolbox/`，只补缺失的

装完会告诉你两件事：屏幕是否点亮、面板地址。

常用参数：

| 参数 | 用途 |
|---|---|
| `--port 9000` | 面板端口（仅首次生成配置时生效） |
| `--version v1.0.9` | 装指定版本，默认最新 |
| `--binary ./r1-toolbox-linux-amd64` | 离线安装，用本地包，不联网 |
| `--from-source` | 从源码编译（改代码 / ARM 主板） |
| `--fix-grub` | 移除 GRUB 里的关屏参数（会改引导配置） |
| `--force` | 跳过硬件检查（无屏环境） |

> **下载卡住**：GitHub 在国内时通时不通。在能上网的机器上取
> `https://github.com/mingyangbest/r1-frontscreen/releases/latest/download/r1-toolbox-linux-amd64`，
> `scp` 到 NAS，然后 `sudo ./install.sh --binary ./r1-toolbox-linux-amd64`。

<details>
<summary>从旧版升级 / 手动管理服务</summary>

- 升级直接重跑 `sudo ./install.sh`，二进制换新、配置不动、服务自动重启。
- 旧版 `install.sh` 把配置写在 `/etc/r1-control/config.yaml`，和程序读的不是一个地方。新脚本会迁移到 `/etc/r1-toolbox/config.yaml`，你设过的端口与风扇曲线不会丢。
- 旧单元是 `Type=simple` 的话，新单元会覆盖它。如果另外加过 drop-in，记得删掉重复的 `Type=` 和 `WatchdogSec=`：

```bash
sudo mkdir -p /etc/systemd/system/r1-toolbox.service.d
printf '[Service]\nType=notify\nWatchdogSec=30\n' | \
  sudo tee /etc/systemd/system/r1-toolbox.service.d/override.conf
sudo systemctl daemon-reload && sudo systemctl restart r1-toolbox
```

- 服务名、二进制名、配置路径沿用上游的 `r1-toolbox`，从上游或旧版升级不用迁移。

```bash
sudo systemctl status r1-toolbox      # 查看状态
sudo journalctl -u r1-toolbox -f      # 看日志
/usr/local/bin/r1-toolbox --version   # 查版本（v0.9.7+；更早的版本会启动第二个实例）
```

</details>

### 方式 C：从源码编译（改代码 / ARM 主板）

```bash
sudo ./install.sh --from-source
```

会装 Go 与 SDL2 开发库再 `make build`。R1 上首次编译约 1 到 3 分钟，ARM 主板只能走这条。没有 Go 环境也可以用 Docker 编译：

```bash
docker compose run --rm build      # 产物落在 ./build/r1-toolbox
```

### 方式 D：Docker 容器运行（实验性）

屏幕渲染需要特权设备访问，容器方式仅作尝试，不保证在所有固件上可用：

```bash
docker compose up -d screen   # privileged + /dev/fb0 + host 网络
```

遇到问题请回退方式 B。

## Web 控制面板

启动后浏览器访问 `http://<设备IP>:8080`，默认直接进入面板，不要求令牌。

需要保护面板时，在配置里把 `web.auth` 改成 `true` 并设置 `web.token`，重启后所有 `/api/*` 要求 `X-Token` 头：浏览器首次访问会提示输入一次，之后存在浏览器本地。令牌在设备屏幕「系统」页点一下可看明文 10 秒，也可以直接读配置文件（路径见下面的 [配置](#配置) 一节）。

令牌只接受 `X-Token` 头，不走 URL 参数，避免被访问日志抄走。连续 8 次错误会锁定该 IP 5 分钟。

能做什么：

| 分组 | 能做什么 |
|---|---|
| 屏幕 | 调亮度、设置自动关屏（永不关闭 / 按分钟）、开屏关屏（关屏要点两次确认） |
| 告警 | 一键开关、温度阈值、Bark 推送、最近记录（只读） |
| 显示 | 主题（墨 / 素 / 沙 / 青）、12 / 24 小时制、天气显隐、刷新节奏（2 / 3 / 5 秒），改完立刻生效 |
| 风扇 | CPU / 机箱风扇的模式与温控曲线、PWM 通道与温度源映射 |
| 灯效 | RGB 模式与颜色（R1 前屏没找到系统级灯效通路，可能看不出变化） |
| 硬件 | hwmon 扫描，列出本机风扇与温度传感器，换机器时用它确定通道 |

## 告警怎么用

面板「告警」卡最上面有一个总开关，默认是开着的。

**开着的时候**：屏幕顶部会出现一条横幅（红色是故障、金色是预警），配了 Bark 的话手机也会收到推送。

**关掉以后**：什么都不发生——不弹横幅、不推手机。阈值和 Bark 地址会被一起清空，避免"说好关了，推送地址还留在机器上"。面板里的历史记录还能看，只是不再新增。

想重新开：点回开关，重新填阈值和 Bark 地址即可。关掉不会影响风扇、亮度、页面显示这些功能。

## 安全说明

面板是明文 HTTP，没有 TLS，请只在内网使用。**默认免登录（`web.auth: false`），同一局域网内任何人都能打开面板并控制这块屏幕**（改亮度、关屏、调风扇）。开启鉴权后，令牌在网络上是明文传输，嗅探者仍可截获。

**不要直接做端口映射到公网。** 确实要外网访问，请在前面加一层带 HTTPS 的反向代理，由反代终结 TLS，并且至少再加一道认证：

```
# Caddy 示例（自动申请证书）
screen.example.com {
    reverse_proxy 192.168.1.10:8080
    basicauth { admin <bcrypt-hash> }
}
```

**令牌没有轮换接口。** 泄露后手改配置文件并重启服务；要关闭鉴权、回到免登录，把 `auth` 改回 `false` 即可（路径与重启方式见 [配置](#配置)）：

```bash
# install.sh 装法
sudo sed -i 's/^\(\s*token:\).*/\1 换成新的8位令牌/' /etc/r1-toolbox/config.yaml
sudo systemctl restart r1-toolbox
```

面板不提供重启服务、执行命令、上传文件这类入口，也不要为了图方便给它加一个。

## 配置

配置与数据的位置取决于安装方式，别按错地方找：

| 装法 | 配置文件 | 数据（历史库 / 告警记录） | 重启 |
|---|---|---|---|
| `install.sh`（systemd） | `/etc/r1-toolbox/config.yaml` | `/var/lib/r1-toolbox/` | `sudo systemctl restart r1-toolbox` |
| fpk（应用中心） | `/vol1/@appconf/r1-frontscreen/config.yaml` | `/vol1/@appdata/r1-frontscreen/` | 应用中心里停止再启动，或 `sudo appcenter-cli stop r1-frontscreen && sudo appcenter-cli start r1-frontscreen` |

程序每 5 秒热重载，改完即生效。字段说明见 [`config.example.yaml`](config.example.yaml)。

最常改的两个开关：

- **自动关屏** `screen.timeout`：`0` 表示永不关闭，其他数字是秒（比如 `1800` 就是 30 分钟）。面板里能直接按分钟改，一般不用动文件。
- **告警总开关** `alerts.enabled`：`false` 表示完全关闭。关闭时会顺手清空阈值和 Bark 地址，避免"关了还留着推送地址"。

天气数据来自[心知天气](https://www.seniverse.com/)免费接口，API Key 继承自上游项目（已随上游公开）。如失效，可自行注册并替换 `internal/netinfo/netinfo.go` 中的 `senKey`。

## 常见问题

**屏幕点不动、也滑不动？**
1.0.4 之前有这个问题：应用用户没被加进 `input` 组，读不到触摸设备。装 1.0.7 即可。手工修：`sudo usermod -aG input r1-frontscreen`，然后重启应用。

**系统页亮度显示 0%，滑条怎么拉都没反应？**
1.0.3 之前配置里写死了一个错误的背光路径。1.0.4 起程序启动时会自己检查，路径不对就换成正确的。升级即可。

**浏览器打不开 `8080`？**
先在应用中心看应用是不是「运行中」。1.0.3 有个「免登录时面板不启动」的 bug，1.0.4 已修。

**告警关掉后，为什么还能看到历史记录？**
历史是只读记录，不会弹横幅，也不会推送。想彻底清空，删掉数据目录里的 `alerts.jsonl` 再重启应用。

**屏幕隔一会儿黑一下，或者应用反复重启？**
1.0.6 修了 Docker 读不到时程序崩溃的问题，升级即可。

## 已知限制

- 侧边 RGB 灯条：上游代码保留了 RGB 模块，但在 R1 前屏硬件上没找到系统级软件控制通路（内核 LED、I2C、ACPI 都没有接口），灯效可能由屏体 MCU 自带
- 设备卡的盘位数来自机型映射表（当前只映射 `HS-AFS-R1` 到 4 盘位），不是硬件读数。Linux 没有暴露盘位数的通用接口。其余字段（机型名、CPU、内存类型与容量、fnOS 版本）全部为系统实读，读不到就整项省略，不填占位符
- 本程序为非官方项目，与海康威视、飞牛官方均无关联，刷写和安装的风险自负

## 更新日志

完整历史见 [CHANGELOG.md](CHANGELOG.md)，每个版本都有 git tag 和 [Release](https://github.com/mingyangbest/r1-frontscreen/releases)。最近几个版本：

- **v1.0.9**：自动关屏改完立即保存，「永不关闭」刷新不再跳回默认
- **v1.0.8**：修面板点「点亮屏幕」后立刻又息屏
- **v1.0.7**：告警可一键关闭（关闭时清空阈值和 Bark 地址）；自动关屏改成「永不关闭 / 按分钟」
- **v1.0.6**：修 Docker 读不到时程序每 10 秒崩一次的问题
- **v1.0.5**：告警恢复记录统一显示「已恢复：」，不再看着像又报了一次
- **v1.0.4**：修「装完后台打不开」和「安装瞬间读不到配置」
- **v1.0.3**：后台默认免登录；修屏幕不能滑动、亮度调不动；数值三色；去掉磁盘容量告警
- **v1.0.2**：数值按区间变色，修告警恢复推送的四处问题
- **v1.0.1**：修面板鉴权可被伪造头绕过、补服务端超时与请求体上限、磁盘扫描加互斥
- **v1.0.0**：改成分发 fpk 应用包，应用中心托管启停，以非特权用户运行

## 项目结构

```
cmd/main.go            程序入口
cmd/preview/           离屏渲染工具，把页面画成 PNG，不参与运行
internal/ui/           屏幕渲染：canvas / design（设计常量与阈值取色）/ textrender / theme / widgets / pages
internal/monitor/      CPU / 内存 / 网络 2 秒采样，磁盘 SMART / Docker 60 秒采样
internal/hardware/     背光、风扇曲线、触摸屏、hwmon 发现
internal/web/          Web 控制面板（gin + 内嵌前端，可选令牌鉴权）
internal/netinfo/      网络信息与天气（30 分钟刷新）
internal/config/       配置热重载（yaml.Node 键级合并，保留注释与键序）
web-ui/                Web 面板前端源码（Vue 3 + Vite）
```

## 开发

```bash
make build          # 或 docker compose run --rm build
go vet ./...
```

## 许可证

本项目继承上游的 GPL-3.0 + Commons Clause 许可证，见 [LICENSE](LICENSE)。任何分发或修改须同样以 GPL-3.0 开源，并保留原版权声明。
