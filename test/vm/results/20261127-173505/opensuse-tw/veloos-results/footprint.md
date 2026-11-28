# VeloOS footprint report

- Host: openSUSE Tumbleweed, kernel 7.3.5-1-default, x86_64, 2 CPUs, 1964.8 MiB RAM
- containerd v2.1.0; image `docker.io/library/busybox:1.37`; network `none`
- Each row: settle 10s, then velod CPU averaged over 20s; memory in MiB
- Test counts are additional to existing workloads; daemon and shim memory includes those workloads
- Host used memory before this script's login: 431.6 MiB (MemTotal - MemAvailable)
- velod RSS/PSS before this script's login: 28.9 / 28.9 MiB
- velod RSS/PSS immediately after login: 25.7 / 25.7 MiB
- velod peak RSS before/after image pull: 91.7 / 91.7 MiB
- Peak RSS is the lifetime high-water mark, including password hashing, not current idle memory

| Test containers added | velod RSS | velod PSS | velod peak RSS | velod CPU % | containerd PSS | VeloOS shims | Shims PSS total | PSS per shim |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 0 | 30.9 | 30.9 | 91.7 | 0.25 | 63.5 | 1 | 12.2 | 12.2 |
| 10 | 33.0 | 33.0 | 91.7 | 1.10 | 63.2 | 11 | 67.4 | 6.1 |

| Disk | MiB |
|---|---:|
| velod binary | 18.4 |
| veloctl binary | 14.5 |
| Data directory (/var/lib/veloos) | 0.1 |

PSS divides shared pages between processes, so it is the fair per-process
number. containerd starts one shim per running container; shims are
reported separately from velod.
