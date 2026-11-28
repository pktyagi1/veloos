# VeloOS distribution matrix

Version 0.0.0, containerd 2.2.1, runc 1.3.4, 2026-11-26T16:45Z

| Distribution | Package | boot | install | check | live | service | reboot | verify |
|---|---|---|---|---|---|---|---|---|
| ubuntu-22.04 | deb | PASS | PASS | PASS | PASS | PASS | PASS | PASS |
| debian-13 | deb | PASS | PASS | PASS | FAIL | PASS | PASS | PASS |
| debian-12 | deb | PASS | PASS | PASS | FAIL | PASS | PASS | PASS |
| rocky-9 | rpm | PASS | PASS | PASS | FAIL | FAIL | - | - |
| alma-9 | rpm | PASS | PASS | PASS | FAIL | FAIL | - | - |
| fedora-45 | rpm | PASS | FAIL | - | - | - | - | - |
| opensuse-tw | rpm | PASS | PASS | PASS | FAIL | PASS | PASS | PASS |
| arch | tar | PASS | FAIL | - | - | - | - | - |
| alpine-3.22 | tar | FAIL | - | - | - | - | - | - |
