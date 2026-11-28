# The binaries are prebuilt, static and stripped: there is no debug info to extract.
%global debug_package %{nil}
%global _build_id_links none

Name:           veloos
Version:        %{pkg_version}
Release:        1%{?dist}
Summary:        Single-host container management
License:        Apache-2.0
BuildArch:      %{rpm_arch}
Source0:        velod
Source1:        veloctl
Source2:        velod.service
Source3:        LICENSE
Source4:        NOTICE
Source5:        THIRD_PARTY_NOTICES

%description
VeloOS is a single-host container management service using containerd.

%prep
cp -p %{SOURCE3} %{SOURCE4} %{SOURCE5} .

%build

%install
install -D -m 0755 %{SOURCE0} %{buildroot}%{_bindir}/velod
install -D -m 0755 %{SOURCE1} %{buildroot}%{_bindir}/veloctl
install -D -m 0644 %{SOURCE2} %{buildroot}%{_unitdir}/velod.service
install -d -m 0700 %{buildroot}%{_sharedstatedir}/veloos

%post
if [ -d /run/systemd/system ]; then
    /usr/bin/systemctl daemon-reload
    if /usr/bin/systemctl is-active --quiet velod.service; then
        /usr/bin/systemctl restart velod.service
    fi
fi

%preun
if [ "$1" -eq 0 ] && [ -d /run/systemd/system ] && /usr/bin/systemctl is-active --quiet velod.service; then
    /usr/bin/systemctl stop velod.service
fi

%postun
if [ -d /run/systemd/system ]; then
    /usr/bin/systemctl daemon-reload
fi

%files
%license LICENSE NOTICE THIRD_PARTY_NOTICES
%{_bindir}/velod
%{_bindir}/veloctl
%{_unitdir}/velod.service
%dir %attr(0700,root,root) %{_sharedstatedir}/veloos
