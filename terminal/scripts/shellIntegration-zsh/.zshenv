# Zsh Shell Integration (.zshenv)
# 仅在首个交互式启动阶段通过临时 ZDOTDIR 引导加载注入的 .zshrc，随后立即恢复原 ZDOTDIR

if [[ -o interactive && -z "${_NODE_ZSH_SI_STAGE:-}" ]]; then
  _NODE_ZSH_SI_STAGE=1
  if [[ -n "${NODE_ORIG_ZDOTDIR+x}" ]]; then
    if [[ -r "${NODE_ORIG_ZDOTDIR}/.zshenv" ]]; then
      source "${NODE_ORIG_ZDOTDIR}/.zshenv"
    fi
  elif [[ -r "${HOME}/.zshenv" ]]; then
    source "${HOME}/.zshenv"
  fi

  # 若用户 .zshenv 修改了 ZDOTDIR，先暂存，等待 .zshrc 阶段还原
  if [[ -n "${_NODE_ZDOTDIR:-}" && "${ZDOTDIR:-}" != "${_NODE_ZDOTDIR}" ]]; then
    export NODE_USER_ZDOTDIR="${ZDOTDIR:-}"
    export ZDOTDIR="${_NODE_ZDOTDIR}"
  fi
else
  if [[ -n "${NODE_ORIG_ZDOTDIR+x}" ]]; then
    export ZDOTDIR="${NODE_ORIG_ZDOTDIR}"
  else
    unset ZDOTDIR
  fi
  unset NODE_ORIG_ZDOTDIR _NODE_ZDOTDIR
  if [[ -r "${ZDOTDIR:-$HOME}/.zshenv" ]]; then
    source "${ZDOTDIR:-$HOME}/.zshenv"
  fi
fi
