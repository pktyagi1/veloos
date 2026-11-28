# VeloOS footprint report

- Host: Rocky Linux 9.9 (Blue Onyx), kernel 5.14.0-741.22.1.el9_9.x86_64, x86_64, 2 CPUs, 1771.1 MiB RAM
- containerd v2.1.0; image `docker.io/library/busybox:1.37`; network `none`
- Each row: settle 10s, then velod CPU averaged over 20s; memory in MiB
- Test counts are additional to existing workloads; daemon and shim memory includes those workloads
- Host used memory before this script's login: 473.3 MiB (MemTotal - MemAvailable)
- velod RSS/PSS before this script's login: 26.6 / 26.6 MiB
- velod RSS/PSS immediately after login: 26.2 / 26.2 MiB
- velod peak RSS before/after image pull: 90.9 / 90.9 MiB
- Peak RSS is the lifetime high-water mark, including password hashing, not current idle memory

| Test containers added | velod RSS | velod PSS | velod peak RSS | velod CPU % | containerd PSS | VeloOS shims | Shims PSS total | PSS per shim |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 0 | 29.3 | 29.3 | 90.9 | 0.15 | 58.0 | 1 | 12.0 | 12.0 |
| 10 | 30.6 | 30.6 | 90.9 | 0.45 | 54.9 | 11 | 64.9 | 5.9 |

| Disk | MiB |
|---|---:|
| velod binary | 18.4 |
| veloctl binary | 14.5 |
| Data directory (/var/lib/veloos) | 0.1 |

PSS divides shared pages between processes, so it is the fair per-process
number. containerd starts one shim per running container; shims are
reported separately from velod.
