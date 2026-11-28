# Security policy

## Supported versions

| Version | Security fixes |
|---|---|
| 1.0.x | Yes |
| Earlier development builds | No |

## Reporting a vulnerability

`velod` runs as root and manages containers, host networking and firewall
rules, so please report suspected vulnerabilities privately:

1. Open <https://github.com/pktyagi1/veloos/security/advisories/new>
   (the repository's **Security** tab, then **Report a vulnerability**).
2. Describe the affected version, host distribution, configuration, steps to
   reproduce and the impact you observed.

Do not open a public issue, pull request or discussion for an unfixed
vulnerability. Reports are acknowledged as soon as possible; fixes are released
as 1.0.x versions and disclosed through a GitHub security advisory after a fix
is available.

## Scope

In scope: `velod`, `veloctl`, the web console, the release packages and their
installers. Vulnerabilities in containerd, runc, the Linux kernel or container
images should be reported to those projects; report them here as well if
VeloOS's defaults or configuration make them exploitable.
