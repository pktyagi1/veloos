# VeloOS footprint report

- Host: Ubuntu 22.04.5 LTS, kernel 5.15.0-203-generic, x86_64, 2 CPUs, 1963.6 MiB RAM
- containerd v2.2.1; image `docker.io/library/busybox:1.37`; network `none`
- Each row: settle 10s, then velod CPU averaged over 20s; memory in MiB
- Test counts are additional to existing workloads; daemon and shim memory includes those workloads
- velod RSS/PSS before this script's login: 26.7 / 26.7 MiB
- velod RSS/PSS immediately after login: 24.5 / 24.4 MiB
- velod peak RSS before/after image pull: 88.5 / 88.5 MiB
- Peak RSS is the lifetime high-water mark, including password hashing, not current idle memory

| Test containers added | velod RSS | velod PSS | velod peak RSS | velod CPU % | containerd PSS | VeloOS shims | Shims PSS total | PSS per shim |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 0 | 26.3 | 26.3 | 88.5 | 0.30 | 53.0 | 1 | 10.6 | 10.6 |
| 10 | 28.3 | 28.3 | 88.5 | 1.05 | 55.1 | 11 | 42.9 | 3.9 |

| Disk | MiB |
|---|---:|
| velod binary | 18.3 |
| veloctl binary | 14.5 |
| Data directory (/var/lib/veloos) | 0.2 |

PSS divides shared pages between processes, so it is the fair per-process
number. containerd starts one shim per running container; shims are
reported separately from velod.
