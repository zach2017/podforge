# syntax=docker/dockerfile:1
#
# podforge devbox: the default image for dev pods.
#
# It runs as an unprivileged user on a read-only root filesystem. The only
# way in is OpenSSH with a certificate from the podforge CA (see sshd_config).
# Bake the tools you need into the image: there is no sudo and no apt at run
# time, by design. Add packages with
#
#   docker build --build-arg EXTRA_PACKAGES="build-essential golang" ...
#
# or start your own image FROM this one.

ARG BASE_IMAGE=ubuntu:24.04
FROM ${BASE_IMAGE}

ARG DEBIAN_FRONTEND=noninteractive
ARG DEV_USER=dev
ARG DEV_UID=1000
ARG DEV_GID=1000
ARG EXTRA_PACKAGES=""

ENV LANG=C.UTF-8

# hadolint ignore=DL3008
RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      openssh-server openssh-client ca-certificates tini \
      bash-completion curl git jq less make nano procps rsync tmux unzip vim-tiny zip \
      python3 python3-pip python3-venv \
      ${EXTRA_PACKAGES} \
 && rm -rf /var/lib/apt/lists/* \
    # The package generates host keys while it installs. Keys baked into an
    # image are shared by everyone who pulls it: remove them. Every workspace
    # gets its own host key from the provisioner at run time.
 && rm -f /etc/ssh/ssh_host_*

# The workspace user. Ubuntu images ship a user "ubuntu" with uid 1000; it is
# replaced so the uid matches what the provisioner sets as runAsUser.
#   - password '*': the account can never log in with a password, but it is
#     not "locked" either (sshd refuses locked accounts).
#   - group tty: an unprivileged sshd must be allowed to hand a terminal to
#     the login session.
RUN set -eux; \
    if id ubuntu >/dev/null 2>&1; then userdel --remove ubuntu; fi; \
    if getent group ubuntu >/dev/null; then groupdel ubuntu; fi; \
    groupadd --gid "${DEV_GID}" "${DEV_USER}"; \
    useradd --uid "${DEV_UID}" --gid "${DEV_GID}" --groups tty --create-home --shell /bin/bash "${DEV_USER}"; \
    usermod --password '*' "${DEV_USER}"; \
    install -d -m 0755 /etc/podforge /etc/podforge/ssh-trust /etc/podforge/ssh-host /opt/podforge /run/podforge

COPY --chmod=0644 sshd_config /etc/podforge/sshd_config
COPY --chmod=0644 welcome.html /opt/podforge/welcome.html
COPY --chmod=0644 profile.sh /etc/profile.d/podforge.sh
COPY --chmod=0755 entrypoint.sh /usr/local/bin/podforge-entrypoint
COPY --chmod=0755 healthcheck.sh /usr/local/bin/podforge-healthcheck
COPY --chmod=0755 podforge-welcome.sh /usr/local/bin/podforge-welcome

USER ${DEV_UID}:${DEV_GID}
WORKDIR /home/${DEV_USER}
EXPOSE 2222 8080
# tini is PID 1: it forwards signals to sshd and reaps the processes that
# finished SSH sessions leave behind.
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/podforge-entrypoint"]
