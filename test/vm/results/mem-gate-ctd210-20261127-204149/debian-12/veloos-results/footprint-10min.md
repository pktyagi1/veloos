# VeloOS footprint report

- Host: Debian GNU/Linux 12 (bookworm), kernel 6.1.0-56-cloud-amd64, x86_64, 2 CPUs, 973.0 MiB RAM
- containerd v2.1.0; image `docker.io/library/busybox:1.37`; network `none`
- Each row: settle 600s, then velod CPU averaged over 30s; memory in MiB
- Test counts are additional to existing workloads; daemon and shim memory includes those workloads
- Host used memory before this script's login: 270.4 MiB (MemTotal - MemAvailable)
- velod RSS/PSS before this script's login: 23.3 / 23.3 MiB
- velod RSS/PSS immediately after login: 22.5 / 22.5 MiB
- velod peak RSS before/after image pull: 86.4 / 86.4 MiB
- Peak RSS is the lifetime high-water mark, including password hashing, not current idle memory

| Test containers added | velod RSS | velod PSS | velod peak RSS | velod CPU % | containerd PSS | VeloOS shims | Shims PSS total | PSS per shim |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 0 | 27.8 | 27.8 | 86.4 | 0.07 | 61.0 | 0 | 0.0 | 0.0 |
| 10 | 30.3 | 30.3 | 86.4 | 0.37 | 61.5 | 10 | 62.3 | 6.2 |

| Disk | MiB |
|---|---:|
| velod binary | 18.4 |
| veloctl binary | 14.5 |
| Data directory (/var/lib/veloos) | 0.2 |

PSS divides shared pages between processes, so it is the fair per-process
number. containerd starts one shim per running container; shims are
reported separately from velod.
footprint gate: containerd + velod PSS with no workloads 88.8 MiB (limit <90); velod PSS with 10 containers 30.3 MiB (limit <40); host used memory 270.4 MiB (informational)
