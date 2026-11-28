# VeloOS footprint report

- Host: Debian GNU/Linux 13 (trixie), kernel 6.12.118+deb13-cloud-amd64, x86_64, 2 CPUs, 1974.2 MiB RAM
- containerd v2.1.0; image `docker.io/library/busybox:1.37`; network `none`
- Each row: settle 10s, then velod CPU averaged over 20s; memory in MiB
- Test counts are additional to existing workloads; daemon and shim memory includes those workloads
- Host used memory before this script's login: 345.9 MiB (MemTotal - MemAvailable)
- velod RSS/PSS before this script's login: 28.2 / 28.2 MiB
- velod RSS/PSS immediately after login: 30.9 / 30.9 MiB
- velod peak RSS before/after image pull: 93.7 / 93.7 MiB
- Peak RSS is the lifetime high-water mark, including password hashing, not current idle memory

| Test containers added | velod RSS | velod PSS | velod peak RSS | velod CPU % | containerd PSS | VeloOS shims | Shims PSS total | PSS per shim |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 0 | 31.7 | 31.7 | 93.7 | 0.15 | 57.9 | 1 | 12.2 | 12.2 |
| 10 | 32.7 | 32.7 | 93.7 | 0.55 | 57.6 | 11 | 66.3 | 6.0 |

| Disk | MiB |
|---|---:|
| velod binary | 18.4 |
| veloctl binary | 14.5 |
| Data directory (/var/lib/veloos) | 0.2 |

PSS divides shared pages between processes, so it is the fair per-process
number. containerd starts one shim per running container; shims are
reported separately from velod.
