# hvm: the image's ENV and the workspace's env, written by hvm-agent at every start
if [ -r /etc/hvm/env ]; then
  . /etc/hvm/env
fi
