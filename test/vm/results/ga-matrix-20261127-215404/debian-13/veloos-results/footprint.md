# VeloOS footprint report

- Host: Debian GNU/Linux 13 (trixie), kernel 6.12.118+deb13-cloud-amd64, x86_64, 2 CPUs, 1974.2 MiB RAM
- containerd v2.1.0; image `docker.io/library/busybox:1.37`; network `none`
- Each row: settle 10s, then velod CPU averaged over 20s; memory in MiB
- Test counts are additional to existing workloads; daemon and shim memory includes those workloads
- Host used memory before this script's login: 348.2 MiB (MemTotal - MemAvailable)
- velod RSS/PSS before this script's login: 28.2 / 28.2 MiB
- velod RSS/PSS immediately after login: 26.3 / 26.3 MiB
- velod peak RSS before/after image pull: 91.5 / 91.5 MiB
- Peak RSS is the lifetime high-water mark, including password hashing, not current idle memory

| Test containers added | velod RSS | velod PSS | velod peak RSS | velod CPU % | containerd PSS | VeloOS shims | Shims PSS total | PSS per shim |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 0 | 27.5 | 27.5 | 91.5 | 0.15 | 57.7 | 1 | 12.2 | 12.2 |
| 10 | 31.5 | 31.4 | 91.5 | 0.45 | 55.9 | 11 | 65.4 | 5.9 |

| Disk | MiB |
|---|---:|
| velod binary | 18.4 |
| veloctl binary | 14.5 |
| Data directory (/var/lib/veloos) | 0.2 |

PSS divides shared pages between processes, so it is the fair per-process
number. containerd starts one shim per running container; shims are
reported separately from velod.
