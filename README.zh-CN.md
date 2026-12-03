# Agents Gate

[English](README.md)

Agents Gate 在客户内网集中管理模型 API 和开发工具订阅。**免费下载使用，固件源码 MIT 开源。** 可自行安装到运行 systemd 的 ARM64 或 x86-64 Linux 主机，也可购买预装整机。

```sh
curl -fsSL https://agents.cc/install.sh | sudo sh
```

从内网浏览器打开 `http://<设备IP>/ui/`，用出厂口令 `llm-gate` 登录，再从顶栏设备名菜单修改口令。离线安装、验证、升级与源码构建见[安装指南](docs/install.zh-CN.md)。

| 目录 | 用途与发布方式 |
| --- | --- |
| [firmware/](firmware/) | Linux 网关固件与管理台。[最新固件 Release](https://github.com/llm-net/agents-cc/releases/latest) 同时提供安装脚本及 SHA-256 校验清单。 |
| [gate/](gate/) | 客户电脑上的开发工具引导器。六个 Linux、macOS、Windows 客户端压缩包与固件同版发布。 |
| [vm-image/](vm-image/) | Firecracker 虚拟机所用的内核与 Ubuntu 根文件系统配方。镜像独立使用 `vm-image-<版本>` 标签发布，构建步骤见[镜像说明](vm-image/README.zh-CN.md)。 |

固件与引导器采用 [MIT 许可证](LICENSE)。虚拟机配方、Linux 内核与 Ubuntu 软件的许可见[镜像许可证说明](vm-image/README.zh-CN.md#许可证)。反馈请参看 [CONTRIBUTING.md](CONTRIBUTING.md)，私密安全报告请参看 [SECURITY.md](SECURITY.md)。
