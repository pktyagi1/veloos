# VeloOS footprint report

- Host: Fedora Linux 45 (Cloud Edition), kernel 7.2.11-300.fc45.x86_64, x86_64, 2 CPUs, 1953.7 MiB RAM
- containerd v2.1.0; image `docker.io/library/busybox:1.37`; network `none`
- Each row: settle 10s, then velod CPU averaged over 20s; memory in MiB
- Test counts are additional to existing workloads; daemon and shim memory includes those workloads
- Host used memory before this script's login: 531.4 MiB (MemTotal - MemAvailable)
- velod RSS/PSS before this script's login: 32.2 / 32.1 MiB
- velod RSS/PSS immediately after login: 24.5 / 24.5 MiB
- velod peak RSS before/after image pull: 96.0 / 96.0 MiB
- Peak RSS is the lifetime high-water mark, including password hashing, not current idle memory

| Test containers added | velod RSS | velod PSS | velod peak RSS | velod CPU % | containerd PSS | VeloOS shims | Shims PSS total | PSS per shim |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 0 | 26.0 | 26.0 | 96.0 | 0.10 | 46.9 | 1 | 10.2 | 10.2 |
| 10 | 27.0 | 27.0 | 96.0 | 0.45 | 47.6 | 11 | 43.1 | 3.9 |

| Disk | MiB |
|---|---:|
| velod binary | 18.4 |
| veloctl binary | 14.5 |
| Data directory (/var/lib/veloos) | 0.1 |

PSS divides shared pages between processes, so it is the fair per-process
number. containerd starts one shim per running container; shims are
reported separately from velod.
