# VeloOS footprint report

- Host: AlmaLinux 9.9 (Chartreuse Bobcat), kernel 5.14.0-741.22.1.el9_9.x86_64, x86_64, 2 CPUs, 1963.1 MiB RAM
- containerd v2.1.0; image `docker.io/library/busybox:1.37`; network `none`
- Each row: settle 10s, then velod CPU averaged over 20s; memory in MiB
- Test counts are additional to existing workloads; daemon and shim memory includes those workloads
- Host used memory before this script's login: 440.8 MiB (MemTotal - MemAvailable)
- velod RSS/PSS before this script's login: 27.0 / 27.0 MiB
- velod RSS/PSS immediately after login: 25.4 / 25.4 MiB
- velod peak RSS before/after image pull: 91.0 / 91.0 MiB
- Peak RSS is the lifetime high-water mark, including password hashing, not current idle memory

| Test containers added | velod RSS | velod PSS | velod peak RSS | velod CPU % | containerd PSS | VeloOS shims | Shims PSS total | PSS per shim |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 0 | 28.1 | 28.1 | 91.0 | 0.15 | 55.1 | 1 | 12.1 | 12.1 |
| 10 | 30.8 | 30.8 | 91.0 | 0.45 | 52.6 | 11 | 64.6 | 5.9 |

| Disk | MiB |
|---|---:|
| velod binary | 18.4 |
| veloctl binary | 14.5 |
| Data directory (/var/lib/veloos) | 0.1 |

PSS divides shared pages between processes, so it is the fair per-process
number. containerd starts one shim per running container; shims are
reported separately from velod.
