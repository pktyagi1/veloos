# VeloOS footprint report

- Host: Debian GNU/Linux 12 (bookworm), kernel 6.1.0-56-cloud-amd64, x86_64, 2 CPUs, 1979.5 MiB RAM
- containerd v2.1.0; image `docker.io/library/busybox:1.37`; network `none`
- Each row: settle 10s, then velod CPU averaged over 20s; memory in MiB
- Test counts are additional to existing workloads; daemon and shim memory includes those workloads
- Host used memory before this script's login: 304.0 MiB (MemTotal - MemAvailable)
- velod RSS/PSS before this script's login: 28.0 / 28.0 MiB
- velod RSS/PSS immediately after login: 26.7 / 26.7 MiB
- velod peak RSS before/after image pull: 92.4 / 92.4 MiB
- Peak RSS is the lifetime high-water mark, including password hashing, not current idle memory

| Test containers added | velod RSS | velod PSS | velod peak RSS | velod CPU % | containerd PSS | VeloOS shims | Shims PSS total | PSS per shim |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 0 | 28.8 | 28.8 | 92.4 | 0.15 | 59.3 | 1 | 12.0 | 12.0 |
| 10 | 31.1 | 31.1 | 92.4 | 0.60 | 56.6 | 11 | 64.0 | 5.8 |

| Disk | MiB |
|---|---:|
| velod binary | 18.4 |
| veloctl binary | 14.5 |
| Data directory (/var/lib/veloos) | 0.2 |

PSS divides shared pages between processes, so it is the fair per-process
number. containerd starts one shim per running container; shims are
reported separately from velod.
