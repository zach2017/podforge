# shellcheck shell=sh
# /etc/profile.d/podforge.sh - sourced by login shells inside a dev pod.

# Tools installed with `pip install --user`, `npm -g` (prefix ~/.local) etc.
case ":${PATH}:" in
  *":${HOME}/.local/bin:"*) ;;
  *) PATH="${HOME}/.local/bin:${PATH}" ;;
esac
export PATH

# One line of orientation for interactive logins.
case "$-" in
  *i*)
    if [ -n "${PODFORGE_WORKSPACE:-}" ] && [ ! -e "${HOME}/.hushlogin" ]; then
      printf 'podforge workspace %s, pod %s. %s persists; the rest of the filesystem is read-only.\n' \
        "${PODFORGE_WORKSPACE}" "${PODFORGE_POD:-$(hostname)}" "${HOME}"
    fi
    ;;
esac
