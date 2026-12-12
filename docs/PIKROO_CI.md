# 在 Pikroo 上运行 ytmGO CI 和管理测试包

`native` 对 main 推送和受信 PR 运行 macOS、Windows、Linux 的原生播放和登录测试，并在 Linux 运行发布脚本单测。`login-macos-intel` 可单独复验 Intel 登录，`macos-network` 用于手动网络诊断。`dev-macos-arm64` 和 `dev-macos-amd64` 分别构建、签名和验收两个架构的开发包。工作流、作业依赖和入库文件见 [CI 配置](../.pikroo/ci.json)。

正式签名、公证、GitHub Releases 和更新源仍使用 [macOS 发布流程](MACOS_ACTIONS.md) 和 [桌面发布流程](DESKTOP_RELEASES.md)。GitHub 上手动运行的 `macOS package` 保留按正式版本号演练打包的 `unsigned` 模式。

## 主设备配置

主设备和执行机安装支持 `generic` 包及构建提交身份的同一版 Pikroo。首次配置时，分别用 `pikroo ci init` 和 `pikroo pkg init` 初始化 CI 和包服务。跨设备时给两项各传 `--listen 私网IP:端口 --url https://主机名:端口`，默认端口分别为 9741、9742。分别启动 `pikroo ci serve` 和 `pikroo pkg serve`。在主设备上从已审阅的 ytmGO 检出执行：

```sh
pikroo ci project approve ytmgo --root .
pikroo ci github watch put ytmgo --project ytmgo --repo mreasonyang/ytmgo \
  --repo-id 1434710376 --public-repo --workflow native --push-ref refs/heads/main \
  --pr-base-ref refs/heads/main --pr-head-ref 'refs/heads/*'
pikroo ci github watch enable ytmgo
pikroo ci github watch reconcile ytmgo
pikroo ci github watch status ytmgo
```

监听按数字 ID 和当前分支 SHA 核对公开仓库。PR 必须来自同一仓库，作者须拥有写入或管理权限。外部贡献可以在审阅后移入受信分支测试。协调器账户需要能读取仓库、PR 和协作者权限的 GitHub 凭据，可使用其已有的 `gh` 登录。需要向 GitHub 回写 Check 时，在监听配置加 `--report --check-app-id APP_ID`，按 Pikroo 操作手册给协调器配置该 GitHub App 的 Checks 写权限和密钥。工作流内容变更后，在主设备重新审阅并批准，再用当前 `config_rev` 更新监听绑定的工作流摘要。

## 执行机配置

在 Pikroo 设备界面为每个执行机账户配对，服务选 CI、项目选 `ytmgo`、角色选 `runner`。在服务账户的 PATH 安装 go.mod 指定的 Go、原生 Rust stable 工具链、Git、Python 3.13 和对应平台的构建依赖。作业使用独立 HOME，PATH 须能直接找到 `cargo` 和 `rustc` 的实际工具链。用 `python` 工具映射 Python 3.13 的绝对路径。

| 执行机 | 标签 | 所需工具 |
| --- | --- | --- |
| macOS arm64 | `ytmgo-build` | Xcode 命令行工具、make、Python，运行播放、登录、网络诊断及 arm64 原生构建和验收 |
| macOS amd64 | `ytmgo-build` | 同上，在 Intel 原生系统构建和验收 Intel 包 |
| Linux amd64 | `ytmgo-build` | build-essential、pkg-config、nasm、libgtk-3-dev、libwebkit2gtk-4.1-dev、libsoup-3.0-dev、libsecret-1-dev、xvfb、xauth、dbus-x11 |
| Windows amd64 | `ytmgo-build` | MSVC 构建工具和 Windows SDK、WebView2、MSYS2 UCRT64 的 gcc 与 make、diffutils。将 UCRT64 和 MSYS2 的 bin 放入 PATH，保证 sh、make 和 gcc 来自该安装 |
| 独立 macOS arm64 签名账户 | `ytmgo-sign` | 受信签名工具、已解锁且允许 codesign 使用的 Developer ID Application 钥匙串 |

两台 macOS 构建机在工具映射中登记验收工具。下例路径和 Team ID 换成本机值。`/opt/ytmgo-trusted` 为管理员安装的已审阅检出，包含完整的 `scripts/release` 目录。构建、验收和签名作业各有独立工作区。验收脚本由机器上的受信安装提供。

```json
{
  "python": ["/opt/python/bin/python3.13"],
  "ytmgo-accept": ["/opt/python/bin/python3.13", "-I", "/opt/ytmgo-trusted/scripts/release/pikroo_development.py", "accept", "--team-id", "YOURTEAMID"]
}
```

在 macOS 构建机启动 `pikroo ci runner --labels ytmgo-build --tools /绝对路径/tools.json --package-formats generic`。Linux 和 Windows 的构建机只需 `python` 映射及 `--labels ytmgo-build`。各自的 PATH 供编译器和子进程使用。

签名账户仅登记 `ytmgo-sign` 标签，独占签名钥匙串，与执行源码的构建账户隔离。将下面的映射保存到签名机，在项目目录之外启动 `pikroo ci runner --labels ytmgo-sign --tools /绝对路径/sign-tools.json`。使用与正式应用相同团队的 Developer ID Application 证书。签名工具先核对上游提交、版本、架构和 ZIP 摘要，然后签名。原生验收机核对团队、应用标识、更新禁用状态和内置组件，成功后包库才接受发布。

```json
{
  "ytmgo-sign": ["/opt/python/bin/python3.13", "-I", "/opt/ytmgo-trusted/scripts/release/pikroo_development.py", "sign", "--team-id", "YOURTEAMID", "--keychain", "/absolute/path/ytmgo-signing.keychain-db"]
}
```

## 日常测试与出包

```sh
# 从 ytmGO 检出手动执行三平台 CI，也可选择 login-macos-intel 或 macos-network
pikroo ci run native --project ytmgo --root . --source commit --ref "$(git rev-parse HEAD)"

# 在主设备从受信检出执行。--ref 接受本地可解析的分支、标签或 SHA
python3 scripts/ci/dev_package.py --ref HEAD --arch arm64
python3 scripts/ci/dev_package.py --ref my-feature --arch all
```

复现单个平台的播放问题时，可在该平台的检出运行 `python3 scripts/ci/native.py playback --count 3`（可选 1、3、5 轮），登录测试使用 `python3 scripts/ci/native.py login`。

播放作业会从 PyPI 下载并校验固定版本的 imageio-ffmpeg 测试工具，也可通过 `YTMGO_FIXTURE_FFMPEG` 指定本机编码器。该工具只在 `build/test-tools` 中生成测试用的可执行文件，不随应用分发。验收使用随应用构建的 FFmpeg 解码本地合成音视频，覆盖跳转、重试、卡顿恢复、视频清晰度和取消请求。每轮必须通过全部指定用例，跳过或缺失均会使作业失败。测试无需账号，也不打开音频设备。

出包命令先固定提交，两种架构各有一个运行 ID。它等待签名及原生验收成功，核对 Pikroo 的预检清单并按摘要将 ZIP、`build.json`、`SHA256SUMS` 发布到项目包库。Pikroo 快照没有 Git 分支，应用内分支显示 `HEAD`，回执保留完整提交。开发包使用 Developer ID 签名，关闭更新，且不公证。普通 CI 不会签名或入库。

命令中断后，在主设备用 `python3 scripts/ci/dev_package.py --resume RUN_ID` 接续已提交的运行。使用 `pikroo ci status RUN_ID` 和 `pikroo ci logs RUN_ID` 排查排队及失败。CI 临时产物按保留策略回收，已入库的测试包继续按运行 ID 提供下载。

## 查找和下载

在已配对且有该项目读权限的设备上运行。桌面端的包管理也支持通用文件，可复制选中版本的下载命令。

```sh
pikroo pkg list --project ytmgo --format generic |
  jq '.[] | {name, version, commit: .source.commit, files: [.files[].name]}'
```

选定包和运行 ID，下载到新目录后校验。

```sh
name=ytmgo-dev-darwin-arm64
run=所选运行ID
settings=$(pikroo pkg configure --project ytmgo --format generic --client curl)
registry=$(printf '%s' "$settings" | jq -er .registry)
ca=$(printf '%s' "$settings" | jq -er .ca_file)
netrc=$(printf '%s' "$settings" | jq -er .env.PIKROO_GENERIC_NETRC)
mkdir "$run" && cd "$run" || exit 1
curl --disable --fail --cacert "$ca" --netrc-file "$netrc" -o build.json "${registry}${name}/${run}/build.json" &&
archive=$(jq -er .archive build.json) &&
curl --disable --fail --cacert "$ca" --netrc-file "$netrc" --remote-name "${registry}${name}/${run}/${archive}" &&
curl --disable --fail --cacert "$ca" --netrc-file "$netrc" --remote-name "${registry}${name}/${run}/SHA256SUMS" &&
shasum -a 256 -c SHA256SUMS
```
