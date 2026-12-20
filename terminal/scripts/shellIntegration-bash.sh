# Bash Shell Integration (OSC 633)
# 通过 --init-file 加载；先按常规交互式 Shell 顺序加载系统与用户配置，再追加无侵入钩子。

case "$-" in
  *i*) ;;
  *) return 0 2>/dev/null || exit 0 ;;
esac

if [[ -n "${_NODE_BASH_SI_LOADED:-}" ]]; then
  return 0
fi
_NODE_BASH_SI_LOADED=1

# 保持与原生非登录交互式 Bash 一致：先加载系统 bashrc，再加载 ~/.bashrc
if [[ -f /etc/bash.bashrc && -r /etc/bash.bashrc ]]; then
  . /etc/bash.bashrc
elif [[ -f /etc/bashrc && -r /etc/bashrc ]]; then
  . /etc/bashrc
fi
if [[ -f "${HOME}/.bashrc" && -r "${HOME}/.bashrc" ]]; then
  . "${HOME}/.bashrc"
fi

export NODE_SHELL_INTEGRATION=1

__node_escape_value() {
  local str="$1"
  case "$str" in
    *['\'';'$'\n'$'\r']*) ;;
    *)
      printf '%s' "$str"
      return 0
      ;;
  esac
  local LC_ALL=C
  local out="" i ch len=${#str}
  for (( i = 0; i < len; i++ )); do
    ch="${str:i:1}"
    case "$ch" in
      '\') out+='\\' ;;
      ';') out+='\x3b' ;;
      $'\n') out+='\x0a' ;;
      $'\r') out+='\x0d' ;;
      *) out+="$ch" ;;
    esac
  done
  printf '%s' "$out"
}

__node_pc_begin() {
  __node_last_status=$?
  __node_in_precmd=1
  return "$__node_last_status"
}

__node_precmd() {
  local _node_status=${__node_last_status:-$?}
  if [[ "${__node_cmd_executed:-0}" == "1" ]]; then
    __node_cmd_executed=0
    printf '\e]633;D;%s\a' "$_node_status"
  elif [[ "${__node_initialized:-0}" == "1" ]]; then
    printf '\e]633;D\a'
  fi
  __node_initialized=1

  printf '\e]633;P;Cwd=%s\a' "$(__node_escape_value "$PWD")"

  # 用 \[...\] 包裹零宽序列，确保 Readline 不误算提示符宽度
  if [[ "${PS1:-}" != *"]633;A"* ]]; then
    PS1="\[\e]633;A\a\]${PS1:-}"
  fi
  if [[ "${PS1:-}" != *"]633;B"* ]]; then
    PS1="${PS1}\[\e]633;B\a\]"
  fi

  __node_in_precmd=0
  __node_ready_for_cmd=1
}

__node_preexec() {
  [[ -n "${COMP_LINE:-}" ]] && return 0
  [[ "${__node_in_precmd:-0}" == "1" ]] && return 0
  [[ "${__node_ready_for_cmd:-0}" != "1" ]] && return 0
  case "${BASH_COMMAND:-}" in
    __node_*) return 0 ;;
  esac

  __node_ready_for_cmd=0
  __node_cmd_executed=1
  local _cmd="${BASH_COMMAND:-}"
  if (( ${#_cmd} > 2048 )); then
    _cmd="${_cmd:0:2048}"
  fi
  printf '\e]633;E;%s\a\e]633;C\a' "$(__node_escape_value "$_cmd")"
}

# 兼容 Bash 5.1+ 数组型 PROMPT_COMMAND 与旧版本字符串型 PROMPT_COMMAND
if [[ "$(declare -p PROMPT_COMMAND 2>/dev/null)" == "declare -a "* ]]; then
  PROMPT_COMMAND=(__node_pc_begin "${PROMPT_COMMAND[@]}" __node_precmd)
else
  _node_trimmed_pc="${PROMPT_COMMAND:-}"
  while true; do
    case "$_node_trimmed_pc" in
      *';'|*' '|*$'\t'|*$'\n')
        _node_trimmed_pc="${_node_trimmed_pc%?}"
        ;;
      *)
        break
        ;;
    esac
  done
  if [[ -n "$_node_trimmed_pc" ]]; then
    PROMPT_COMMAND="__node_pc_begin; ${_node_trimmed_pc}; __node_precmd"
  else
    PROMPT_COMMAND="__node_pc_begin; __node_precmd"
  fi
  unset _node_trimmed_pc
fi

trap '__node_preexec' DEBUG
