# VeloOS footprint report

- Host: Ubuntu 22.04.5 LTS, kernel 5.15.0-203-generic, x86_64, 2 CPUs, 1963.6 MiB RAM
- containerd v2.2.1; image `docker.io/library/busybox:1.37`; network `none`
- Each row: settle 10s, then velod CPU averaged over 20s; memory in MiB
- Test counts are additional to existing workloads; daemon and shim memory includes those workloads
- velod RSS/PSS before this script's login: 26.1 / 26.1 MiB
- velod RSS/PSS immediately after login: 24.1 / 24.1 MiB
- velod peak RSS before/after image pull: 89.3 / 89.3 MiB
- Peak RSS is the lifetime high-water mark, including password hashing, not current idle memory

| Test containers added | velod RSS | velod PSS | velod peak RSS | velod CPU % | containerd PSS | VeloOS shims | Shims PSS total | PSS per shim |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 0 | 25.5 | 25.5 | 89.3 | 0.30 | 54.1 | 1 | 10.6 | 10.6 |
| 10 | 27.5 | 27.5 | 89.3 | 1.15 | 56.9 | 11 | 43.0 | 3.9 |

| Disk | MiB |
|---|---:|
| velod binary | 18.3 |
| veloctl binary | 14.5 |
| Data directory (/var/lib/veloos) | 0.2 |

PSS divides shared pages between processes, so it is the fair per-process
number. containerd starts one shim per running container; shims are
reported separately from velod.
