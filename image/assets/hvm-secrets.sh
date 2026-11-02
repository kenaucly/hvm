# hvm: exported secrets, written by hvm-agent at every start
if [ -r /run/hvm/env ]; then
  _hvm_sock=${SSH_AUTH_SOCK:-}
  . /run/hvm/env
  if [ -n "$_hvm_sock" ] && [ "$_hvm_sock" != "${SSH_AUTH_SOCK:-}" ]; then
    export SSH_AUTH_SOCK_FORWARDED=$_hvm_sock
  fi
  unset _hvm_sock
fi
