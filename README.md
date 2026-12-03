# Agents Gate

[简体中文](README.zh-CN.md)

Agents Gate is a self-hosted gateway for model APIs and developer-tool subscriptions. Install the firmware on an ARM64 or x86-64 Linux host with systemd, or use a preinstalled appliance. It is free to download and use, and the firmware source is available under the [MIT license](LICENSE).

```sh
curl -fsSL https://agents.cc/install.sh | sudo sh
```

Open `http://<device-ip>/ui/` on the local network and sign in with the factory password `llm-gate`. Change it from the device-name menu. See the [installation guide](docs/install.md) for offline installation, verification, updates, and source builds.

| Directory | Contents and releases |
| --- | --- |
| [firmware/](firmware/) | Static Linux gateway and administration console. The [latest firmware release](https://github.com/llm-net/agents-cc/releases/latest) also includes the installer and SHA-256 checksums. |
| [gate/](gate/) | Launcher for developer tools on Linux, macOS, and Windows. Each firmware release includes the corresponding six client archives. |
| [vm-image/](vm-image/) | Recipe for the Firecracker guest kernel and Ubuntu root filesystem. These images have their own `vm-image-<version>` release tags and [build guide](vm-image/README.md). |

The firmware and launcher use MIT. The VM image recipe, kernel, and Ubuntu software have [separate license terms](vm-image/README.md#license). See [CONTRIBUTING.md](CONTRIBUTING.md) for feedback and [SECURITY.md](SECURITY.md) for private security reports.
