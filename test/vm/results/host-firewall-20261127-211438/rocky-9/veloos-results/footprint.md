# VeloOS footprint report

- Host: Rocky Linux 9.9 (Blue Onyx), kernel 5.14.0-741.22.1.el9_9.x86_64, x86_64, 2 CPUs, 1771.1 MiB RAM
- containerd v2.2.1; image `docker.io/library/busybox:1.37`; network `none`
- Each row: settle 10s, then velod CPU averaged over 20s; memory in MiB
- Test counts are additional to existing workloads; daemon and shim memory includes those workloads
- Host used memory before this script's login: 477.0 MiB (MemTotal - MemAvailable)
- velod RSS/PSS before this script's login: 32.5 / 32.5 MiB
- velod RSS/PSS immediately after login: 25.9 / 25.9 MiB
- velod peak RSS before/after image pull: 97.0 / 97.0 MiB
- Peak RSS is the lifetime high-water mark, including password hashing, not current idle memory

| Test containers added | velod RSS | velod PSS | velod peak RSS | velod CPU % | containerd PSS | VeloOS shims | Shims PSS total | PSS per shim |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 0 | 32.3 | 32.3 | 97.0 | 0.15 | 55.0 | 1 | 11.0 | 11.0 |
| 10 | 34.3 | 34.3 | 97.0 | 0.45 | 55.1 | 11 | 59.9 | 5.4 |

| Disk | MiB |
|---|---:|
| velod binary | 18.4 |
| veloctl binary | 14.5 |
| Data directory (/var/lib/veloos) | 0.1 |

PSS divides shared pages between processes, so it is the fair per-process
number. containerd starts one shim per running container; shims are
reported separately from velod.
