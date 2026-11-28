# VeloOS footprint report

- Host: openSUSE Tumbleweed, kernel 7.3.5-1-default, x86_64, 2 CPUs, 1964.8 MiB RAM
- containerd v2.1.0; image `docker.io/library/busybox:1.37`; network `none`
- Each row: settle 10s, then velod CPU averaged over 20s; memory in MiB
- Test counts are additional to existing workloads; daemon and shim memory includes those workloads
- Host used memory before this script's login: 457.2 MiB (MemTotal - MemAvailable)
- velod RSS/PSS before this script's login: 34.8 / 34.7 MiB
- velod RSS/PSS immediately after login: 26.9 / 26.9 MiB
- velod peak RSS before/after image pull: 97.6 / 97.6 MiB
- Peak RSS is the lifetime high-water mark, including password hashing, not current idle memory

| Test containers added | velod RSS | velod PSS | velod peak RSS | velod CPU % | containerd PSS | VeloOS shims | Shims PSS total | PSS per shim |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 0 | 29.8 | 29.8 | 97.6 | 0.15 | 56.5 | 1 | 12.1 | 12.1 |
| 10 | 36.7 | 36.7 | 97.6 | 0.60 | 59.1 | 11 | 65.0 | 5.9 |

| Disk | MiB |
|---|---:|
| velod binary | 18.4 |
| veloctl binary | 14.5 |
| Data directory (/var/lib/veloos) | 0.1 |

PSS divides shared pages between processes, so it is the fair per-process
number. containerd starts one shim per running container; shims are
reported separately from velod.
