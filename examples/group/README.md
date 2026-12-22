# A group of two repositories

`group.yaml` names two members, `api` and `web`; `web` depends on `api` and
reads a file from a read-only snapshot of the tree `api`'s run left, made in
`web`'s state directory when `web` is launched. See
[docs/groups.md](../../docs/groups.md).

The members of a group are different git repositories, so copy the example
out of this one to try it:

```bash
cp -R examples/group /tmp/gogol-group && cd /tmp/gogol-group
for m in api web; do (cd $m && git init -q && git add -A && git commit -qm init); done

gogol group validate group.yaml
gogol group run group.yaml          # prints the group id
gogol group status <group-id>
gogol group land <group-id>         # checks both members, then lands them
```

After the landing each repository's branch has its run's commit:
`api/contract.txt` and `web/client.txt`.
