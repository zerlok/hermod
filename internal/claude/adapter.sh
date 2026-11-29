# Starts Claude's ACP adapter, claude-agent-acp, with the Claude a program
# started here runs: the environment's CLAUDE_CODE_EXECUTABLE, else `claude`
# found on PATH. The adapter is installed without the Claude it would
# otherwise bundle, so it is told which one to run, as an absolute path; it is
# found where the adapter starts, so both are on the same workstation.
#
#   sh -c "$(cat adapter.sh)" adapter
CLAUDE_CODE_EXECUTABLE=${CLAUDE_CODE_EXECUTABLE:-$(command -v claude)}
case $CLAUDE_CODE_EXECUTABLE in
/*) ;;
*)
  echo 'no claude found on PATH for claude-agent-acp' >&2
  exit 2
  ;;
esac
export CLAUDE_CODE_EXECUTABLE
exec claude-agent-acp
