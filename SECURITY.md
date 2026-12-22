# Security policy

## Supported versions

Security fixes are released for the latest minor version. gogol supports
macOS and Linux, and builds with Go 1.27 or later.

## Reporting a vulnerability

Please do not open a public issue for a vulnerability. Report it privately
through GitHub: on the repository's **Security** tab choose **Report a
vulnerability**. Include the affected version, what an attacker can do, and
steps to reproduce if you have them.

You can expect an acknowledgement within a week. Once a fix is released, the
advisory is published with credit to the reporter unless you prefer
otherwise.

## What gogol does and does not protect

gogol runs the commands and agent CLIs a workflow names, as your user. An
agent acts on model output, and model output can be steered by the text the
agent reads.

- **Workflow and runner files are code.** They run shell commands and
  programs with your privileges. Run only workflows and runners you trust.
- **The write boundary is not a sandbox.** It compares and restores the
  files git sees in the working directory; it does not stop writes
  elsewhere (see [docs/limitations.md](docs/limitations.md)).
- **The OS sandbox is opt-in** (`--sandbox` or `execution.sandbox`). It
  confines where agent tasks may write (Seatbelt on macOS, bubblewrap on
  Linux); it does not restrict reading, the network or signals, and shell
  tasks and checks are not confined.
- **Checks and reviews are evidence, not guarantees.** A review by a second
  agent can be steered by the text it reviews; checks are the deterministic
  part.
- **The state directory is trusted.** Treat it as sensitive: it holds
  prompts, replies and logs of every run.
- **`gogol serve` is for this machine.** It listens on loopback only and
  needs the token it prints; the token is in `serve.json` in the state
  directory, so any process of your user can read it, as it can read the
  state itself. The token also takes decisions on waiting tasks, as
  `gogol resume` does (`--read-only` turns that off), and each decision is
  refused if the run moved since the page showed it. It does not serve
  TLS: reach it from elsewhere through
  `ssh -L`, not through a proxy or an open port. Output of agents and
  checks is shown as text, under a content security policy that runs only
  the console's own scripts.

Reports about the points above as designed are not vulnerabilities. A way
around a documented guarantee, such as an agent writing into the state
directory under the sandbox or a change to a protected path that is not
restored, is.
