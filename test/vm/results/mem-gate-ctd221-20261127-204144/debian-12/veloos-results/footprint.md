# VeloOS footprint report

- Host: Debian GNU/Linux 12 (bookworm), kernel 6.1.0-56-cloud-amd64, x86_64, 2 CPUs, 973.0 MiB RAM
- containerd v2.2.1; image `docker.io/library/busybox:1.37`; network `none`
- Each row: settle 10s, then velod CPU averaged over 20s; memory in MiB
- Test counts are additional to existing workloads; daemon and shim memory includes those workloads
- Host used memory before this script's login: 284.2 MiB (MemTotal - MemAvailable)
- velod RSS/PSS before this script's login: 32.3 / 32.3 MiB
- velod RSS/PSS immediately after login: 27.1 / 27.1 MiB
- velod peak RSS before/after image pull: 97.4 / 97.4 MiB
- Peak RSS is the lifetime high-water mark, including password hashing, not current idle memory

| Test containers added | velod RSS | velod PSS | velod peak RSS | velod CPU % | containerd PSS | VeloOS shims | Shims PSS total | PSS per shim |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 0 | 28.5 | 28.5 | 97.4 | 0.15 | 56.7 | 1 | 11.2 | 11.2 |
| 10 | 31.1 | 31.1 | 97.4 | 0.45 | 53.6 | 11 | 60.8 | 5.5 |

| Disk | MiB |
|---|---:|
| velod binary | 18.4 |
| veloctl binary | 14.5 |
| Data directory (/var/lib/veloos) | 0.2 |

PSS divides shared pages between processes, so it is the fair per-process
number. containerd starts one shim per running container; shims are
reported separately from velod.
