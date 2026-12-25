# Windows 连接远程 Kali 指南（OpenSSH 免密/脚本非交互自动化）

本文档说明如何在 Windows 原生 PowerShell 环境下，通过 OpenSSH 自动化连接和操作远程 Kali 虚拟机（支持脚本自动化执行命令与文件传输，无需手动交互输入密码）。

---

## 1. 远程环境信息速查

| 配置项 | 参数值 | 说明 |
|---|---|---|
| **主机 IP** | `192.168.113.130` | 局域网/虚拟机 IP |
| **SSH 端口** | `22` | 默认端口 |
| **用户名** | `root` | 最高管理员权限 |
| **密码** | `Huawei@123` | 登录密码 |
| **工作目录** | `/data/` | 项目主工作区 |
| **环境组件** | Linux kali 6.19.14 (x86_64) | 已安装 Python 3.13、smali/baksmali、apksigner、zipalign |

---

## 2. 交互式登录（手动在终端打开）

如果您直接在 Windows Terminal / PowerShell 中进行人工交互调试，只需运行：

```powershell
ssh root@192.168.113.130
# 输入密码：Huawei@123
```

---

## 3. 非交互自动化执行机制（SSH_ASKPASS 原理）

### 3.1 为什么普通的 `echo 密码 | ssh` 会失败？
Windows 自带的 OpenSSH（`OpenSSH_for_Windows_9.5p2`）处于安全考虑：
1. **不支持命令行传密**：没有类似 `--password` 的参数；
2. **不支持管道重定向传密**：默认强制要求从终端设备（TTY）读取密码，因此 `echo 密码 | ssh` 或管道输入会被直接拒绝。
3. Windows 默认未安装 `sshpass` 或 `plink` 等三方交互工具。

### 3.2 终极解决方案：利用 `SSH_ASKPASS` 机制
OpenSSH 原生支持 `SSH_ASKPASS` 接口：**当标准输入是非 TTY 终端时，OpenSSH 会执行该环境变量指定的外部程序，并将其标准输出作为认证密码。**

#### 第一步：准备密码输出脚本
在本地目录已创建 `E:\TempDir\_askpass.cmd`，内容如下：
```cmd
@echo off
echo Huawei@123
```

#### 第二步：在 PowerShell 会话中设置环境变量
```powershell
$env:SSH_ASKPASS         = 'E:\TempDir\_askpass.cmd'
$env:DISPLAY             = ':0'       # OpenSSH 触发 askpass 的必要条件
$env:SSH_ASKPASS_REQUIRE = 'force'    # 强制在所有连接下使用 askpass
```

#### 第三步：使用管道触发非交互登录
使用 `'' |` 作为标准输入（提供非 TTY 管道输入），即可触发 OpenSSH 执行 `_askpass.cmd` 自动填充密码：
```powershell
'' | ssh -o StrictHostKeyChecking=no root@192.168.113.130 "uname -a"
```

---
