# Run commands on another computer

Available from protocol 33 on Linux and macOS, to Linux, macOS and Windows 11 hosts over SSH.
Discover `schema remote check` and the `on` option of `schema command run` first.
Native Windows builds and Docker mode cannot start remote runs; WSL can.

## Use what the project declares

- `[remote.hosts.NAME] host_env` names the variable that holds the address. The address never belongs in `devtools.toml`; do not write one there or ask for it to be committed.
- `run_on` of the command, else of `[remote]`, lists places in the order in which they are tried. `local` is this computer. `run --on NAME` overrides both for one run.
- An empty variable means that this user does not use the host: the run silently takes the next place. With `--on NAME` it is `remote_host_missing`.
- Only a failed connection moves on to the next place. Login, platform and transfer errors stop.
- Commands with `serve`, `bind` or `compose`, and everything started with `process` or `project`, run here. `--proxy`, `--no-proxy` and `--replace` do not combine with a host.
- `remote check [NAME]` reports state, system, Git and omitted variables without running a command. It copies the same devtools build there, so treat it as a write on that host.

On a Windows host, `exec` runs programs of Windows; `sh` exists only when it is on the search path there. `remote_source_unsupported` lists names or links in `facts.remote_names` that the host cannot hold; nothing ran. Let the user choose between renaming, `exclude` and, for links, Developer Mode there.

Adding or changing `[remote]` sends the folder and the shell variables to that host. Do it only when the user asked for that host. Every user of the same `devtools.toml` needs a build that knows these fields.

## Know what goes along

- The folder goes as it is, committed or not, with the Git state of a repository. Files that Git ignores stay here unless the command names them in `inputs`.
- Outside Git, `exclude` must be declared. Propose entries from what is in the folder, and let the user confirm; `exclude = []` sends everything.
- A secret file that is not ignored goes along. `inputs` are stored on the disk of the host. Keep secrets in the vault: injected values travel in the connection only and are masked as usual.
- Shell variables go along except login variables and those with paths that exist only here. An exported token goes along, too.
- Ignored results come back only when `outputs` names them. Everything else that changed, including commits, tags and staged files, comes back by itself, also after a failed command.
- A nested `dvt run` on the host gets its values from the vault here. Other devtools commands there read the storage of that host.

## Read the result

- The exit code is the one of the command. Notices about the place, received files and reconnects are on stderr of text output only.
- `remote_changes_kept`: the command ended, but something also changed here. What is here stayed; `facts.remote_kept` tells where the other version is. Exit code 3 replaces only a 0. Compare before choosing a version.
- `remote_result_unknown`: the command may still run. Never start it again to find out. Use `remote attach`, which returns the remaining output, exit code and files.
- Without a terminal a lost connection is retried for 2 minutes, then ends with that error. The command keeps running on the host.
- A new run in the same project first receives an earlier result and applies its files, without its output. Use `remote attach` before it when the output matters.
- Several waiting commands: take the ID from `facts.remote_runs`.
- `remote stop` ends the command and drops its result; files that it changed stay on the host. Use it only for a run that the user wants to end.
- `process list` does not show remote runs.

Tool requirements are checked on the host. Install nothing there without authorization.
