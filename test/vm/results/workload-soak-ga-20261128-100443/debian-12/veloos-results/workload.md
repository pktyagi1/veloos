# VeloOS workload qualification

velod 1.0.0, containerd v2.1.0, 2 vCPU, 1979 MiB RAM, Debian GNU/Linux 12 (bookworm), 2026-11-28T04:39:58Z

50 containers on the default network: 3 write 1 MiB of random data at random offsets with fsync to their own 128 MiB managed volume, continuously (CPU limit 0.5 each); wl-50 traps SIGTERM and is restarted during the soak; the rest run sleep.

- Running containers (including matrix-keepalive): 51; VeloOS shims: 51
- Host used memory with the workload: 679 MiB
- velod writes in 600s without API activity: 0 bytes to storage; 99614 write system calls, including socket IPC with containerd
- containerd writes in the same 600s: 0 bytes to storage

## Interactive latency under sustained volume writes

100 sequential rounds; wl-01 completed 956 fsynced 1 MiB writes meanwhile.

| Operation | Samples | Failed | p50 ms | p95 ms | Max ms |
|---|---|---|---|---|---|
| list | 100 | 0 | 140 | 210 | 320 |
| inspect | 100 | 0 | 20 | 40 | 60 |
| exec | 100 | 0 | 110 | 300 | 630 |
| host | 100 | 0 | 10 | 20 | 30 |
| console | 100 | 0 | 20 | 20 | 30 |
| run | 50 | 0 | 1820 | 2350 | 3190 |

## 7200s soak

1216 rounds of list, inspect, exec, host info and console page, 5 s apart; a short-lived container ran and was deleted every 6 rounds and wl-50 was restarted every 30 rounds.

| Operation | Samples | Failed | p50 ms | p95 ms | Max ms |
|---|---|---|---|---|---|
| list | 1216 | 0 | 170 | 350 | 760 |
| inspect | 1216 | 0 | 30 | 60 | 130 |
| exec | 1216 | 0 | 120 | 430 | 830 |
| host | 1216 | 0 | 20 | 30 | 70 |
| console | 1216 | 0 | 20 | 30 | 80 |
| churn-run | 202 | 0 | 2141 | 2650 | 10920 |
| churn-delete | 202 | 0 | 160 | 530 | 740 |
| restart | 40 | 0 | 1040 | 1620 | 1861 |

- wl-01: 224710 fsynced 1 MiB writes during the soak
- wl-02: 224192 fsynced 1 MiB writes during the soak
- wl-03: 225079 fsynced 1 MiB writes during the soak
- Automatic container restarts: 0
- velod PSS median: 32 MiB at 600-1800s, 33 MiB at 6000-7200s; maximum 34 MiB
- velod open files median: 113 then 113; maximum 113
- containerd PSS maximum: 66 MiB
- Lowest MemAvailable: 1094 MiB
- velod PID unchanged: yes
