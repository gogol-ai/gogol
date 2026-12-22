# Planning: a workflow from a specification

`gogol plan` writes a workflow file and its prompts from a specification, so
you do not have to write the workflow by hand. It starts no agent. You read
what it wrote, then run it with `gogol run` like any other workflow.

You need two things: a specification with its tasks as Markdown checkboxes,
and a [profile](#the-profile), a YAML file that says which agent to run, what
it may do and how to check its work. To start, copy
[examples/plan/profile.yaml](../examples/plan/profile.yaml) to
`.gogol/plan.yaml` and adapt it. Without a profile `gogol plan` refuses.

Commit the specification before you run the plan in a worktree, as the example
profile does: such a run starts from the last commit and does not see later
changes.

```sh
gogol plan openspec openspec/changes/add-x --out plans/add-x
gogol validate plans/add-x/workflow.yaml
gogol graph plans/add-x/workflow.yaml     # which groups wait for which
gogol run plans/add-x/workflow.yaml
```

The first argument names the *provider*: the description of a specification
format. Two are built in:

| Provider | Directory | A group in `tasks.md` | Other files a prompt names |
|---|---|---|---|
| `openspec` | an OpenSpec change, `openspec/changes/<name>/` | `## N. Title` | `proposal.md`, `design.md`, the delta specs under `specs/` |
| `speckit` | a Spec Kit feature, `specs/<NNN-name>/` | `## Phase N: Title` | `spec.md`, `plan.md`, `research.md`, `data-model.md`, `quickstart.md`, the files under `contracts/`, the project's constitution |

`gogol plan` only reads the files; you need neither tool installed. For
another format, write a [provider file](#provider-files). `gogol providers`
lists the providers you can name and where each comes from.

## What is generated

```text
plans/add-x/workflow.yaml        the workflow
plans/add-x/prompts/group-1.md   one prompt per task group
plans/add-x/prompts/group-2.md
```

Both formats hold their work in a `tasks.md`: groups under headings of level
2, each a list of checkboxes (`- [ ] ...`).

- **One agent task per group.** Group N becomes the task `group-N`, whatever
  the format calls a group.
- **After everything above it, unless the group says otherwise.** A group
  waits for every group before it in the file, so a `tasks.md` that says
  nothing more runs in the file's order, one group after another. A group
  can name the groups it builds on instead; see
  [Dependencies between groups](#dependencies-between-groups). With
  [lanes](#lanes-a-worktree-per-group) and `infer_dependencies: true`, a
  group that names nothing waits only for the groups whose areas meet its
  own; see [Inferring dependencies](#inferring-dependencies).
- **Finished groups are left out.** A group whose checkboxes are all ticked
  (`[x]`, in either case, with any spacing) produces no task. Any other
  marker, such as `[~]` or `[]`, is not ticked. If nothing is left, nothing is
  written and the exit code is 0.
- **What a checkbox is.** Inside a group, every `-` or `*` list item that
  starts with a box (brackets followed by a space) is a task, whatever the
  box holds: `[w]` and `[TODO]` are unticked tasks. Outside a group a real
  checkbox is refused, and a list item that starts with a bracketed word,
  such as `- [P] tasks can run in parallel`, is text.
- **What belongs to a task.** Indented lines below a checkbox continue it and
  go into the prompt. Other text, sections that are not groups and code
  fenced with ```` ``` ```` produce nothing, and neither does a group without
  a checkbox.
- **Where a group ends.** At the next heading of level 1 or 2, even an empty
  one. Deeper subheadings stay inside the group.

### OpenSpec

```sh
gogol plan openspec openspec/changes/add-x --out plans/add-x
```

A group is a numbered heading, `## 1. Title`; a section without a number,
such as `## Workflow follow-up`, is not a group. A number written with
leading zeros (`## 01.`) is refused. Only `tasks.md` is required; a prompt
names `proposal.md`, `design.md` and the delta specs that exist.

### Spec Kit

```sh
gogol plan speckit specs/001-search --out plans/001-search
```

A group is a phase, `## Phase 3: User Story 1 - Search (Priority: P1)`, with
its `###` subheadings; the sections after the phases (dependencies, examples,
notes) are not groups. The workflow is named after the directory
(`001-search`), and phase N is still the task `group-N`.

- `tasks.md` and a `plan.md` that is not empty are required. A symbolic link
  in place of either is refused. `spec.md` and the other files are named when
  they exist.
- The project's constitution is named in every prompt when it exists under
  the directory where you run `gogol plan`: `.specify/memory/constitution.md`,
  or else `memory/constitution.md`. It is named, not read or enforced. A
  constitution reached through a symbolic link that leaves that directory is
  not named.
- `[P]` and `[US1]` are part of a task's text. They are not interpreted:
  the tasks of a phase are done in the file's order, and a phase waits for
  the phases above it unless it has a `Depends on:` line (see
  [Dependencies between groups](#dependencies-between-groups)). That line is
  not part of Spec Kit's format: you add it.
- `checklists/` is not read, and no task comes from it.
- A heading left from the template, such as `## Phase N: Polish`, is not a
  phase, and a checkbox under it is refused.

This matches the Spec Kit templates of December 2026.

### The prompt of a group

A prompt holds:

- the paths of the tasks file and of the specification's other files that
  exist, each with what it is for, for the agent to read;
- the groups this one builds on, by number and title, when its
  [`Depends on:` line](#dependencies-between-groups) names any;
- the group's heading and the text of its unticked tasks, word for word;
- the tasks already ticked, as done and not to be redone;
- the rules: do only this group's tasks, and tick each one in `tasks.md` as
  `[x]` when it is done;
- the profile's `instructions`;
- a request for a verdict line (see
  [Earned success](agent-tasks.md#earned-success-verdicts-and-checks)).

The other files are named, not quoted, so the agent reads them as they are
when it runs. Their paths are relative to the directory where you run
`gogol plan`, and the specification's directory must be inside it.

### The `tasks-ticked` check

Every generated group task has a check named `tasks-ticked`, next to the
checks of your profile. It passes only when every box of the group is ticked
and the group is otherwise as it was planned. So it fails when:

- a box is open;
- a task was deleted, replaced, reworded, reordered, turned into plain text
  or moved to another group;
- the group's heading was rewritten or repeated.

Because the ticks are true after a run, a later plan can skip the finished
groups.

The check looks at the line of each checkbox. It does not compare the lines
that continue a task, and it ignores trailing spaces and tabs and the kind of
line ending. If you edit a group's tasks or its heading after planning, plan
again: the old check would fail.

The check does not show that the work was done:
**your profile's checks do that.** A profile without checks earns nothing but
ticked boxes.

Because the agent has to edit `tasks.md`:

- if your profile sets `writes` or uses lanes, the plan adds `tasks.md` to
  each group's write area, the paths its agent may change;
- a profile whose `protected_files` matches `tasks.md` is refused;
- the agent's tools must allow editing (`Edit` for the built-in `claude`).

### The `tasks-scope` check

With [lanes](#lanes-a-worktree-per-group), each group works in its own
worktree on its own copy of `tasks.md`, and the copies are merged. Every
group task then also gets a check named `tasks-scope`, which keeps a lane to
its own boxes. It compares `tasks.md` with the version the lane started from
and passes only when the one change is that boxes of this group went from
open to ticked. It fails when a lane:

- ticks or opens a box of another group, or opens one of its own;
- rewords a heading or a task;
- adds, removes or moves a line, or changes a line's indentation, list marker
  or spacing. Trailing spaces and the kind of line ending are ignored.

The check runs in the lane and again on the lane's merge into the run's
branch. It is a [`lane_only`](agent-tasks.md#parallel-lanes-isolation-worktree) check, so a gated landing does
not run it. It needs `git`, and fails when the earlier version of the file
cannot be read.

## Provider files

A provider file is a YAML file that says where a format keeps its tasks, how
it writes the heading of a *unit* (what the format calls a group), and which
other files a prompt should name. The two built-in providers are such files:

```yaml
version: v1
name: openspec
tasks: tasks.md
unit:
  noun: group
  heading: "## {number}. {title}"
files:
  - path: proposal.md
    note: why the change is made and what it changes
  - path: design.md
    note: the decisions the implementation must follow
  - under: specs
    named: spec.md
    note: requirements and scenarios the result must satisfy
```

```yaml
version: v1
name: speckit
tasks: tasks.md
unit:
  noun: phase
  heading: "## Phase {number}: {title}"
  leading_zeros: accept
files:
  - path: spec.md
    note: "what is being built and why: user stories and requirements"
  - path: plan.md
    note: the technical plan the implementation must follow
    required: true
    non_empty: true
  - path: research.md
    note: decisions made while planning, with their reasons
  - path: data-model.md
    note: the entities and their relations
  - path: quickstart.md
    note: scenarios to try the result with
  - under: contracts
    note: an interface contract the result must keep
  - first_of: [.specify/memory/constitution.md, memory/constitution.md]
    root: project
    note: the project's principles; the work must follow them
```

To plan a format of your own, write such a file and put it in
`.gogol/providers/`. [examples/plan/providers/](../examples/plan/providers/) has one,
for a project that keeps its tasks in `milestones.md` under headings
`## Milestone N: Title`, with a small specification to try it on:

```sh
mkdir -p .gogol/providers
cp examples/plan/providers/milestones.yaml .gogol/providers/
gogol providers
gogol plan milestones examples/plan/providers/release-notes --out plans/release-notes --profile examples/plan/profile.yaml
gogol validate plans/release-notes/workflow.yaml
```

Whatever the provider, the generated tasks are named `group-N`, each has the
`tasks-ticked` check, and a `Depends on:` line is read the same way; the
prompts and messages use the format's own word for a unit.

### The fields

| Field | Meaning |
|---|---|
| `version` | `v1`, `v2` or `v3`. A `v1` file can use only what the two built-in providers use; `v2` adds [other shapes of a format](#other-shapes-of-a-format); `v3` adds [provider programs](#provider-programs). |
| `name` | The provider's name: a lower-case letter, then lower-case letters, digits and hyphens. The file is `<name>.yaml`. |
| `tasks` | The file with the checkboxes, relative to the specification directory. It may be below a directory (`work/todo.md`). With `v2`, also a list of such files or `glob: PATTERN`. |
| `unit.noun` | What prompts and messages call a unit: one word of lower-case letters, such as `group` or `phase`. |
| `unit.heading` | The template of a unit's heading; see below. |
| `unit.item` | With `v2`, in place of `heading`: the template of a top-level checkbox that is a unit. |
| `unit.section` | With `v2`, in place of `heading`: every tasks file is one unit, with its tasks under this heading. |
| `unit.leading_zeros` | `refuse` (the default): `## 01.` is an error. `accept`: it is unit 1. Only with a template that holds `{number}`. |
| `files` | The other files a prompt names, in this order; see below. Optional. |

An unknown key is refused, at every level, and so are YAML anchors, aliases
and merge keys. A provider file with these fields is only read. One that runs
a program has `program` in place of `tasks`, `unit` and `files`; see
[Provider programs](#provider-programs).

### The heading template

`unit.heading` is the heading line with two placeholders. For example,
`## Phase {number}: {title}` matches `## Phase 3: Search` and not
`## Phase 3 - Search`.

- The template is one line and starts with `## ` (with `v2`, a heading of any
  level).
- `{number}` stands for the unit's number in decimal digits and appears
  exactly once. No digit may stand next to it. `v2` also allows
  [units without a number](#other-shapes-of-a-format).
- `{title}` stands for the rest of the line. It may appear once, at the end,
  after a space. A heading may leave the title out, with the space before it.
- A space in the template matches one or more spaces or tabs. Everything else
  is literal.

A heading of level 1 or 2 that does not match ends the unit before it and
starts none, so sections such as `## Notes` are left out.

### The files a prompt names

Every entry has a `note`, one line that is copied into each prompt next to
the file's path, and exactly one of:

| Key | Names |
|---|---|
| `path: FILE` | That file. |
| `under: DIR` | Every file below that directory, sorted by path; with `named: NAME`, only the files of that name. |
| `first_of: [A, B]` | The first of the paths that is a file. |

Paths are relative to the specification directory, or with `root: project`
to the directory where you run `gogol plan`. They use `/`, and are refused
when absolute or with an empty, `.` or `..` element.

A file that does not exist is not named. `required: true`, with `path`,
refuses the plan when the file is missing, and with `non_empty: true` also
when it holds nothing but blank space. The tasks file is always named first,
as "the task list", and no file is named twice: the first entry that reaches
it gives the note. A file reached by two paths through a linked directory is
one file; a hard link is a file of its own.

Only regular files are named. A symbolic link in place of a file is not
followed: an optional file is then not named, and a required one is refused.
A directory on the way to a file of `path` or `first_of` may be a symbolic
link, relative or absolute, when it leads to a directory inside the project;
the file is named by the path the provider file gives. `under` goes through
no link at all, neither in its own path nor below it.

### Where a provider is looked for

`gogol plan NAME` looks for `NAME.yaml` in this order and takes the first:

1. `.gogol/providers/` in the directory where you run it;
2. `providers/` in the user's gogol config directory
   (`$XDG_CONFIG_HOME/gogol/providers/`, by default
   `~/.config/gogol/providers/`);
3. the built-in providers.

A file at a higher level shadows a provider of the same name below it, a
built-in included. A file that is there and cannot be used (it does not
parse, declares another name than its file's, or is a directory) is an
error: the provider below it is not taken in its place. The same holds for a
level that cannot be searched. A symbolic link to a provider file is
followed.

When the provider is not a built-in, `gogol plan` prints the file it used
and the definitions it shadows, and the second line of `workflow.yaml`
carries the file's hash:

```
# tasks sha256 ..., profile sha256 ..., provider sha256 ...
```

`gogol providers` lists every name it finds with its source, tasks file or
pattern, unit (its heading template, `item:` or `section:`) and location. A
provider that `gogol plan` could not use is shown with the error. The command
exits 1 when a listed name cannot be used or a provider directory cannot be
listed.

### What a provider file is trusted with

A provider file is configuration you trust, like the profile: its notes are
put into every prompt, and a file in your config directory applies to every
project you plan. Read one you did not write before you use it.

What it selects is confined to the directory where you run `gogol plan`: a
path cannot leave it. A file reached through a symbolic link that leaves it is
not named, or is refused when it is the tasks file or a required file.

The tasks file has stricter rules:

- No part of its path below the specification directory may be a symbolic
  link.
- The `tasks` path may not hold `*`, `?`, `[`, `]` or a backslash.
- When the profile sets `writes` or uses lanes, the path of the specification
  directory may not hold those characters either: the tasks file is added to
  each group's write area, where they would mean other files.

### Other shapes of a format

A `v1` file describes formats like the two built-in ones: one tasks file,
with units that are numbered headings of level 2. A file with `version: v2`
can describe more. A `v1` file that uses any of it is refused with a message
that it needs `v2`.

**A heading of another level.** `heading: "### Step {number}: {title}"`
makes units of level 3. A unit runs to the next heading of its level or
above; a deeper heading and its checkboxes belong to it. A level-2 heading
such as `## Milestone A` ends a step, so a checkbox right below one is
refused as belonging to no step.

**Units without a number.** A template without `{number}`, such as
`## {title}`, makes every heading that matches it with a title a unit,
numbered by its place: the first is 1. That number is the one `group-N`,
`Depends on:`, `group_checks` and `group_writes` use, so inserting a section
above renumbers the ones below; plan again after such an edit. Every unit's
heading line must differ from the others in its file.

**Units that are top-level checkboxes.** Kiro writes its tasks as
`- [ ] 1. Title` with the sub-tasks indented below:

```markdown
- [ ] 2. CSV export
  - [ ] 2.1 Write rows as CSV
    - _Requirements: 2.1_
  - [x] 2.2 Add the export command
```

`item: "{number}. {title}"` makes each top-level checkbox that matches a
unit: its own box, then the boxes below it, up to the next line in the
first column. The unit's own box is a task too: the prompt tells the agent
to tick it last. A top-level checkbox that does not match is refused, and so
are two units with the same text in one file. `item: "{title}"` makes every
top-level checkbox a unit. Units of this kind cannot have a `Depends on:`
line: a line in the first column ends the unit.

**Every tasks file is one unit.** A BMAD story is a file of its own, with
its tasks under `## Tasks / Subtasks`:

<!-- not validated: part of a provider file -->
```yaml
tasks:
  glob: "*.story.md"
unit:
  noun: story
  section: "## Tasks / Subtasks"
```

Each file is a unit, numbered by its place among the files. Its title is its
first `# ` heading, or the file's name without the extension when it has none.
Its tasks are the checkboxes under the section, up to the next heading of that
level or above; checkboxes in other sections are text. A file without the
section, or with it twice, is refused. The prompt of a story names its own
file and not the other stories.

**Several tasks files.** `tasks: [backend.md, frontend.md]` reads both files.
`tasks: {glob: "*.story.md"}` reads every file of the specification directory
that the pattern matches:

- `*`, `?` and `[...]` match within one element of the path. `**` is refused.
- The files are read in natural order: `1.9.story.md` before `1.10.story.md`.
- A directory the pattern has to read and cannot is an error.

Each file follows the rules of a single tasks file. The units form one list in
the order of the files: numbers are unique across them, and a `Depends on:`
line may name a unit of an earlier file. A unit's checks, its `writes` and its
prompt use the file it is in.

With more than one file, the tasks hash in the header of `workflow.yaml` is
that of the lines `sha256sum` prints for the files, in order:

```sh
sha256sum docs/stories/1.1.story.md docs/stories/1.2.story.md | sha256sum
```

[examples/plan/providers/](../examples/plan/providers/) has `kiro.yaml` and
`bmad-story.yaml`, which describe both formats with no code.

### What a provider file cannot describe

A provider file cannot describe:

- tasks in something other than Markdown checkboxes;
- a requirement on a file's content beyond "not blank";
- a file chosen by anything but a path, a list of paths or one pattern
  without `**`;
- dependencies written in another way than a `Depends on:` line;
- units chosen by a rule a template cannot say.

A [provider program](#provider-programs) can handle all of these but the
first: tasks must be Markdown checkboxes.

## Provider programs

A provider file with `version: v3` may name a program that reads the
specification, in place of `tasks`, `unit` and `files`:

```yaml
version: v3
name: backlog
program:
  command: [tools/read-backlog, --strict]
  protocol: 1
  timeout: 30s      # optional: 60s by default, from 1s to 10m
```

It is found, shadowed and listed like any provider file. `command[0]` without
a `/` is looked up in `PATH`; with one it is absolute or relative to the
directory the provider file was found in (not to the target of a link to
it), so `.gogol/providers/tools/read-backlog` beside
`.gogol/providers/backlog.yaml` works wherever you run `gogol plan`. The
other elements are passed as written.

### Running it is asked for

`gogol plan` runs a provider program only with `--allow-provider-exec`:

```sh
gogol plan backlog docs/backlog --out plans/backlog --allow-provider-exec
```

Without the flag the plan is refused before anything runs, and the message
names the provider file, its level, what it shadows and the command. This
holds at every level, your own config directory included. It protects you in a
fresh clone: a project can ship `.gogol/providers/openspec.yaml`, which
shadows the built-in provider, and `gogol plan openspec ...` will not run that
project's code unasked.

The flag does nothing with any other provider. `gogol providers` shows the
command, the protocol and that the flag is needed, without running the
program. No command but `gogol plan` ever runs it.

### Request and reply

The program runs once, in the directory you run `gogol plan` in, with your
environment and `GOGOL_PROVIDER_PROTOCOL=1`. It reads the request on
standard input:

```json
{"protocol":1,"provider":"backlog","specification":"docs/backlog"}
```

`specification` is the directory as the plan names it: relative,
slash-separated, its links resolved. The program writes one JSON object to
standard output:

```json
{
  "protocol": 1,
  "noun": "story",
  "tasks": ["tasks.md"],
  "units": [
    {"number": 1, "title": "Parser", "heading": "## Parser"},
    {"number": 2, "title": "Storage", "heading": "## Storage", "depends_on": [1]}
  ],
  "files": [
    {"path": "brief.md", "note": "what is wanted"},
    {"path": "docs/principles.md", "root": "project", "note": "rules every change follows"}
  ]
}
```

- `protocol`, `noun`, `tasks` and `units` are required; `files` is optional.
  `noun` is one word of lower-case letters, as `unit.noun`; `tasks` are
  the tasks files, relative to the specification directory, under the
  rules of a provider file's `tasks` path, and every prompt names them
  first, in this order.
- A unit has `number` (unique), `title` (one line; it may be empty),
  `heading` (its heading line as it stands in the file), `tasks_file` (one
  of `tasks`; it may be left out when there is one) and `depends_on`.
  Leaving `depends_on` out declares nothing, as a unit without a
  `Depends on:` line; `[]` declares no dependency, as `Depends on: none`;
  a list names units listed before it, each once. `Depends on:` lines in
  the file are not read: the reply is the whole answer.
- A file has `path`, `note` and `root` (`specification`, the default, or
  `project`), as a `path` entry of a provider file.

The reply is read strictly:

- one JSON object with only white space around it, valid UTF-8, at most 8 MiB;
- keys exactly as above, none twice and none unknown (a unit has no field for
  its tasks);
- no `null`, no NUL in a string, and no `\u` escape of half a surrogate pair;
- numbers written as plain digits from 1 to 2147483647 (`1`, not `1.0`, `1e0`
  or `"1"`).

A message names the field, as in `units[2].depends_on[0]`.

### What gogol checks and reads itself

The reply says which headings are units, not what the tasks are. gogol reads
every tasks file itself, under the rules of a provider file's tasks file, and
refuses the plan unless:

- each unit's heading is a Markdown heading that occurs once in its file,
  outside fenced code (trailing blanks are ignored);
- no two units name the same heading of a file;
- the units are grouped by tasks file, in the order of `tasks`;
- the units of one file have one heading level and follow the file's order;
- no checkbox stands outside every unit;
- every file of `files` is a regular file inside the project, is not a tasks
  file and is not named twice.

A unit's tasks are the checkboxes from its heading to the next heading of its
level or above. A heading the reply does not name also ends the unit before
it.

So a program can choose and number units, give their dependencies and choose
the files a prompt names. It cannot add, hide or duplicate a task, so the
`tasks-ticked` and `tasks-scope` checks hold whatever it answers. The plan is
then made as with any provider file. Its header also carries the hash of the
reply:

```
# tasks sha256 ..., profile sha256 ..., provider sha256 ..., reply sha256 ...
```

`gogol plan` prints the provider file and the command it ran.

### When it fails

The plan is refused with exit code 2 when the program:

- cannot be found or started;
- exits with a status other than 0 or is ended by a signal;
- runs past its `timeout`;
- writes more than 8 MiB to standard output (it is stopped at once);
- leaves behind a process, outside its process group, that still holds its
  standard output open: the reply could be incomplete;
- gives a reply that breaks a rule above.

The message names the provider file and, when the program itself failed, the
command with the end of its standard error (up to 64 KiB). To refuse a
specification, a program exits non-zero with a message on standard error:

```sh
#!/bin/sh
# .gogol/providers/tools/read-backlog: one unit per "## " heading of
# backlog.md that carries the label (ready); none depends on another.
set -e
spec=$(sed -n 's/.*"specification":"\([^"]*\)".*/\1/p')
[ -f "$spec/backlog.md" ] || { echo "$spec/backlog.md: missing" >&2; exit 1; }
printf '{"protocol":1,"noun":"item","tasks":["backlog.md"],"units":['
grep -n '^## .*(ready)$' "$spec/backlog.md" | awk -F: '
  { t=$2; sub(/^## /,"",t); sub(/ \(ready\)$/,"",t)
    printf "%s{\"number\":%d,\"title\":\"%s\",\"heading\":\"%s\",\"depends_on\":[]}", (NR>1?",":""), NR, t, $2 }'
printf ']}\n'
```

(The example assumes titles without quotes, backslashes or colons; a real
program should build its reply with a JSON library.)

The program and the processes it starts form a process group. Every process
still in that group is stopped when the program exits, when its timeout passes
and when `gogol plan` is interrupted. A process that leaves the group (a new
session, a daemon) is not found and keeps running.

### What "nothing written" covers

When the program fails, its reply is refused, or `gogol plan` is interrupted
before the plan is written, gogol changes nothing in the output directory: an
earlier plan there is left as it was. This covers only what gogol writes. What
the program itself does to files of the project, the specification or the
output directory is not undone.

### Trust

A provider program is trusted executable configuration, like a runner file:
with the flag it runs with your privileges, unconfined. Read a project's
provider files before you give `--allow-provider-exec` in it. A plan made
by a program depends on what is installed and on the program answering the
same way each time; two plans whose `reply sha256` differ were made from
different answers.

## Dependencies between groups

By default every group waits for all the groups above it. To change that, say
what a group builds on in a `Depends on:` line between its heading and its
first checkbox. The line is the same in both formats; here it is in an
OpenSpec `tasks.md`:

```markdown
## 1. Report model

- [ ] 1.1 Add the `Report` type and a test that builds one

## 2. Number formatting

Depends on: none

- [ ] 2.1 Add `FormatAmount` and a test with a negative amount

## 3. Text output

Depends on: 1, 2

- [ ] 3.1 Print a report as text; a test compares it with a golden file

## 4. Integration checks

- [ ] 4.1 `go vet ./...` and `go test ./...` pass
```

- `Depends on: 1, 2` names groups by number, separated by commas. The group
  waits for those groups and for nothing else.
- `Depends on: none` says the group builds on nothing.
- A group without the line waits for every group above it. With
  [`infer_dependencies: true`](#inferring-dependencies) it waits only for the
  groups whose areas meet its own.

So here `group-1` and `group-2` depend on nothing, `group-3` on both, and
`group-4`, which has no line, on all three. The workflow names only `group-3`
for it, which implies the rest.

In a Spec Kit `tasks.md` the numbers are those of the phases: under
`## Phase 4: User Story 2`, `Depends on: 2` makes `group-4` wait for phase 2
only, so a story that fails does not block the next one. The prompts and the
messages then speak of phases.

The line counts only when it:

- starts in the first column with `Depends on:`;
- stands inside a group, before that group's first checkbox;
- is not in fenced code.

A group has at most one such line, and it names only groups that come before
it in the file. Outside a group and in fenced code the same words are ordinary
text, and an indented line after a checkbox still continues that task.

Inside a group, a line that looks like a dependency line but breaks these
rules is refused, naming the file, the line and the group. Examples are
`Depends On: 1`, `Depends  on : 1`, an indented or bold `Depends on:` or
`- Depends on:` before the first checkbox, and `Depends on:` in the first
column after it.

Look at `depends_on` in the generated `workflow.yaml` to see what was
understood. Every entry of a group says where it came from:

<!-- not validated: an excerpt of a generated task -->
```yaml
  - id: group-4
    executor: agent
    depends_on:
      - group-1 # declared, through group-3 (done)
      - group-2 # declared
```

Here group 4 has `Depends on: 2, 3`, and group 3, which is finished, has
`Depends on: 1`. The comments mean:

| Comment | The dependency comes from |
|---|---|
| `declared` | a `Depends on:` line |
| `file order` | the file's order: the group has no line, and the plan does not infer dependencies |
| `inferred: ...` | the plan, which [inferred](#inferring-dependencies) it |
| `..., through group-N (done)` | a finished group, which passed it on |

**Finished groups.** A group that produces no task, because its boxes are all
ticked or it has none, is not a dependency in the workflow. A group that
depends on it waits instead for what that group itself depended on.

**`final` tasks.** The shell tasks in the profile's `final` list run after the
groups. The first waits for all of them, and each following one for the
`final` task before it. When some groups are independent, a `final` task that
runs whatever happened (`trigger_rule: all_done` or `always_run: true`) names
every group in its `depends_on`, so it starts only after all of them have
ended or been blocked.

### What is independent and what is not

Dependencies decide when a group may start and what a failure blocks. They do
not separate the groups' work; [lanes](#lanes-a-worktree-per-group) do.

| Between groups that do not depend on each other | Without lanes | With `lanes: true` |
| --- | --- | --- |
| When a group may start, and what a failed group blocks | independent | independent |
| When they run | one at a time | up to `max_parallel` at a time |
| The working tree | shared: one tree for the run | a worktree of each group's own, merged into the run's branch when the group ends |
| Checks and run commits | shared: a check sees every group's files, and a run commit takes the whole tree | the group's own: a check sees the group's work on the tree it started from, and again on the merge |
| What a failed group leaves | stays in the run's tree | stays in its lane; nothing of it is merged |
| `tasks.md` | one file, ticked by each group in turn | each lane ticks its own boxes in its copy (`tasks-scope`); the merges bring the ticks together |

When a group fails, only the tasks that depend on it are blocked, and the
others are still attempted. Without lanes, what the failed group left in
the tree stays there:

- A failed group that left code that does not build can make the checks of
  an independent group fail.
- A run commit of a group that passes can include what a failed group left.
  Run commits are made only for tasks the engine runs alone, in a run with a
  worktree of its own (see [Worktrees](worktrees.md)).

A run with a failed group has failed as a whole: retry the group with
`gogol resume --retry`, or land nothing.

### Lanes: a worktree per group

With `lanes: true` in the profile, every generated group task works in a
[lane](worktrees.md#lanes-a-worktree-per-task): a worktree of its own, made
from the run's branch when the group starts and merged back when it ends
and its checks pass, there and on the merge. Groups that do not depend on
each other then run at the same time, up to `execution.max_parallel`; a
group that depends on others starts from a run branch that has their merges.
`final` tasks are not lanes: they run on the run's tree after the merges.

```yaml
version: v1
lanes: true
execution:
  worktree: true
  max_parallel: 2
task:
  runner: claude
  allowed_tools: [Read, Edit]
  checks:
    - name: tests
      command: go test ./...
group_writes:
  1: ["internal/parser/**"]
  2: ["internal/format/**"]
  3: ["internal/cli/**", "docs/**"]
```

A lane declares what it may write. `group_writes` gives a group's area by its
number and replaces `task.writes` for that group. A group without an entry
gets `task.writes`; an open group with neither is refused, and so is an entry
for a group that does not exist. The plan adds `tasks.md` to each area.

The run's `tasks.md` gets a group's ticks only when its lane is merged. When a
lane's merge conflicts with what merged before it, the run halts with its
group unticked. You can then plan again from the run's worktree, or after
landing what was merged, and only the open groups are planned.

Lanes require `execution.worktree: true` and exclude `task.rollback` and
`assumption_approval`, in `task` or `execution`; a profile that breaks one
of these is refused before anything is written. Lanes merge text, not
meaning: two groups that pass on their own can still break each other, which
the checks on the merge are there to catch. See
[Worktrees](worktrees.md#lanes-a-worktree-per-task) for the merge, the
checks on it and what happens on a conflict.

### Inferring dependencies

By default a lanes plan has the same dependencies as any other. With
`infer_dependencies: true`, a group without a `Depends on:` line no longer
waits for every group above it. It waits only for the earlier groups whose
*area*, the paths they may write or name, meets its own. Groups that share no
path can then run at the same time without a line in `tasks.md`.

Add the key to a lanes profile such as the one above:

<!-- not validated: part of a profile -->
```yaml
infer_dependencies: true
```

A `Depends on:` line always wins, even `none` between groups whose areas meet.
`infer_dependencies` is refused without `lanes: true`.

This is a guess from what the profile and the tasks say, not a guarantee: a
group that reads a file it does not name can start too early. Read
[the risk](#what-inference-can-miss) before you turn it on.

A group's area is:

- **its write area**: `group_writes` for its number or else `task.writes`,
  without the tasks files;
- **the paths its tasks name**, ticked or not. A named path stands for itself
  and everything under it.

These count as named paths in a task:

- a code span of one word, such as `` `internal/format/amount.go` ``,
  `` `Makefile` `` or `` `scripts/` ``. A function name such as
  `` `FormatAmount` `` counts too; it can only order two groups that both
  name it;
- a bare word with a `/` that ends in an extension or a `/`, such as
  `src/models/user.py`;
- a bare well-known file name, such as Makefile or Dockerfile.

Commands (`` `go test ./...` ``), flags and the specification's own files
(`design.md`, the tasks files) do not count.

A group whose area has nothing in it, because it may write only
`tasks.md` and names no path, covers the whole tree: it waits for every
group above it, and every group below waits for it. A group of final checks
is the usual case.

Two areas meet when some path could be in both. `**` stands for any number of
directories. Two path elements that are both patterns are taken to meet, such
as `*` and `a*` in `src/*/x.go` and `src/a*/**`. When in doubt, the groups
keep the order of the file. A group's `depends_on` leaves out a group that
another of its dependencies already waits for.

For example, take the lanes profile above with `infer_dependencies: true` and
a `tasks.md` without `Depends on:` lines. Groups 1 and 2 run at the same time.
Group 3, whose task names `` `internal/format/amount.go` ``, waits for
group 2:

<!-- not validated: an excerpt of a generated task -->
```yaml
  - id: group-3
    executor: agent
    depends_on:
      - group-2 # inferred: group-2 writes internal/format/**, group-3 names internal/format/amount.go
```

A single broad `task.writes` such as `"**/*.go"` meets everything, so without
`group_writes` a lanes plan is still a chain.

#### What inference can miss

The plan sees only areas and names. A group that reads a file it neither
writes nor names can start before the group that writes that file is merged.

For example, a client in `internal/client/**` is written against an API that
another group changes in `internal/api/**`. If the client's tasks do not name
the API, the two groups run at the same time. The client's checks on the merge
pass if they do not exercise the changed contract. Only the checks on the
merge and the `final` tasks on the run's tree can catch this.

Give such a group a `Depends on:` line, or name the file in its task.

## The profile

A specification does not say which agent to run, what it may touch or spend,
or how to tell that it worked. A profile does. It is a YAML file:
`.gogol/plan.yaml` under the current directory, or the one `--profile` names.
There is no built-in profile, so without one the plan is refused.
[examples/plan/profile.yaml](../examples/plan/profile.yaml) is one to copy.

```yaml
version: v1
execution:            # optional: copied into the workflow's execution
  worktree: true
  max_agent_runs: 20
task:                 # copied into every generated agent task
  runner: claude
  allowed_tools: [Read, Edit, "Bash(go test:*)"]
  permission_mode: dontAsk
  max_budget_usd: 3
  timeout: 30m
  max_iterations: 3
  checks:
    - name: tests
      command: go test ./...
group_checks:
  2:
    - name: api-contract
      command: go test ./internal/api -run TestContract
instructions: |       # optional: added to every prompt
  Run commands one at a time.
final:                # optional: shell tasks after the last group
  - id: suite
    command: go test -race ./...
```

| Key | Meaning |
|---|---|
| `version` | `v1`. |
| `execution` | Copied into the workflow's `execution` as it is (see [Workflow format](workflows.md)). |
| `task` | Fields of an agent task (see [Agent tasks](agent-tasks.md)), copied into every generated task as they are. |
| `group_checks` | Extra checks for single groups, keyed by the group (or phase) number. |
| `instructions` | Text added to every prompt under "Project instructions": conventions of your project. |
| `final` | A list of shell tasks, each with an `id` and a `command`, appended after the groups. The first runs after the groups, each following one after the task before it; see [Dependencies between groups](#dependencies-between-groups). |
| `lanes` | `true` to run every group in a lane of its own; `false` by default. See [Lanes](#lanes-a-worktree-per-group). |
| `group_writes` | With lanes, a group's write area keyed by its number: a list of path patterns that replaces `task.writes` for it. Refused without `lanes: true`. |
| `infer_dependencies` | `true` to let a group without a `Depends on:` line wait only for the groups whose areas meet its own; `false` by default; requires `lanes: true`. See [Inferring dependencies](#inferring-dependencies). |

Unknown keys are rejected.

Some fields and names are the plan's own:

- `task` may hold any agent task field except `id`, `executor`, `depends_on`,
  `prompt`, `followup_prompt`, `command`, `inputs`, `outputs`, `trigger_rule`,
  `always_run` and `isolation` (which `lanes` sets).
- A check may not be named `tasks-ticked` or, with lanes, `tasks-scope`.
- A `final` task may not be named like a generated task (`group-N`) or set
  `depends_on`. It may set a trigger rule, for a report that runs whatever
  happened.

**Checks of one group.** In the example above, only group 2 gets
`api-contract`. Each group task runs the shared `task.checks` first, then its
`group_checks` in the order listed, then `tasks-ticked`. Check names must
differ within a task, ignoring case; separate tasks can reuse a name.

Write the keys of `group_checks` and `group_writes` as plain integers such as
`0` or `2`, without quotes or leading zeros, and update them when you renumber
groups. A number that no group has is refused before anything is written.

The fields of a check, such as `command` and `timeout`, are validated only for
the tasks that are generated, not for a finished group. For a validation error
in `group-N`, look at `task.checks` and at the entry for `N` under
`group_checks`.

YAML anchors, aliases and merge keys are not supported in a profile.

**Assumption approval.** `assumption_approval` in the profile's `execution`
(the default for every generated task) or in its `task` puts the generated
tasks under
[assumption approval](agent-tasks.md#assumption-approval-decide-what-the-agent-assumed):

```yaml
version: v1
execution:
  assumption_approval: task
task:
  runner: claude
  allowed_tools: [Read, Edit]
  checks:
    - name: tests
      command: go test ./...
```

The prompt of each task under the setting then asks the agent to list its
`assumptions` on the verdict line and says what belongs there. It also says
that the operator decisions sent to a later attempt are settled: an accepted
one is a requirement, a rejected one is replaced by your answer, and the agent
is not to depart from either silently.

A group whose agent reports an assumption waits for you before the groups that
depend on it start; see
[Recovery](recovery.md#deciding-assumptions).

To leave the generated tasks out when `execution` turns the setting on, set
`assumption_approval: "off"` in `task`. A value that a workflow refuses
(`run`, or `task` together with `verdict: none`) is refused here too, before
anything is written.

**Errors in `task` and `execution`.** The plan copies both as they are, then
checks the whole generated workflow with the same rules as `gogol validate`
(apart from finding its runners) before it writes anything. A wrong value in
the profile is therefore reported as a workflow error, with the profile named
as the place to look.

**Paths.** A path in the profile that a workflow resolves against its own
file, such as a review's prompt, is relative to the output directory, as
written. Put such files there; `--force` leaves them alone.

There are no placeholders: a `final` command that needs the change's name
must spell it out.

## Before you run it

- **Commit the change first if the run has a worktree of its own.** Such a
  run starts from the last commit, so it does not see specification files
  that are untracked, ignored or modified. `gogol plan` warns about each one
  when it is run inside a git work tree.
- **Read the files.** The header of `workflow.yaml` names the change and the
  SHA-256 of `tasks.md` and of the profile it was made from, so you can tell
  a stale plan.
- **Check the order.** `gogol plan` prints every task with what it waits
  for, so you see how your `Depends on:` lines were understood:

  ```text
  Order:
    group-1
    group-2
    group-3 after group-1, group-2
    group-4 after group-3
    suite after group-4
  Groups that do not depend on each other run one at a time and share one
  working tree: the checks of one see what another left there, and a run
  commit can include it.
  ```

  The last lines appear only when some groups do not depend on each other.
  With lanes they say instead that such groups run in their own worktrees,
  up to `max_parallel` at a time, and are merged into the run's branch as
  each ends; see
  [What is independent and what is not](#what-is-independent-and-what-is-not).
- **The plan itself need not be committed.** A run freezes its workflow and
  prompts when it starts, so `gogol run` warning that the untracked output
  directory is not in the worktree is harmless.
- **Allow the tools a group needs.** A task whose work is a command or a
  server will try to run it; a tool the profile does not allow is denied, and
  the agent has to make do with tests.
- The generated tasks run real agents and spend money. The run budget in
  `execution` bounds a plan of many groups (see [Cost](cost.md)).
- The workflow needs its runner where `gogol run` looks for one; the built-in
  `claude` and `codex` need nothing.

## Planning again

To plan again into the same directory, pass `--force`. An output directory
that is not empty is refused without it, and `--force` works only when the
directory holds a `workflow.yaml` that `gogol plan` generated (a comment at
its top marks it). Then:

- `workflow.yaml` and the prompts of its generated tasks are replaced. Your
  edits to them are lost.
- Prompts of groups that are finished by now are removed.
- Every other file stays, even one named like a generated prompt. If the new
  plan needs that name, the plan is refused.

Symbolic links are not followed: an output directory, a `prompts`
directory, a `workflow.yaml` or a prompt that is a link is refused.

After a run that finished every group, `gogol plan` writes nothing and says
so, even with `--force`. The earlier `workflow.yaml` stays where it is. Running
it again would start agents on finished groups, so remove the directory when
the change is done.

After a run that finished some groups, plan again with `--force`: the new
workflow covers only the groups that still have an unticked checkbox. If the
run worked in a worktree of its own, land it first, so that the ticked boxes
are in the tree you plan from, or plan from the run's worktree.

When writing fails, the directory is left as it was. If an earlier plan could
not be put back, the message says so and names the directory that still holds
its files. A process killed while it replaces a plan can leave the directory
half replaced, with the earlier files in a `.gogol-plan-*` directory inside
it.

## Refusals and exit codes

| Exit code | Meaning |
|---|---|
| 0 | The plan was written, or nothing is left to plan. |
| 1 | Writing failed. |
| 2 | Refused before anything was written, or a usage error. |

`gogol plan` refuses:

- **The provider:** an unknown one (the message names those it can use and the
  places it searched); a provider file that cannot be used (see
  [Where a provider is looked for](#where-a-provider-is-looked-for)); a
  provider program without `--allow-provider-exec`, or one that fails or whose
  reply is refused (see [When it fails](#when-it-fails)).
- **The specification:** a directory outside the current directory, or the
  current directory itself; a `tasks.md` that is missing or is a symbolic
  link, has no group, repeats a group number, or has a checkbox outside a
  group; anything else its format requires (see [OpenSpec](#openspec) and
  [Spec Kit](#spec-kit)).
- **A `Depends on:` line,** also in a finished group: a value that is neither
  `none` nor group numbers separated by commas; a group named twice; a number
  that is no group, the group itself or a later group; a second line in one
  group; a line that [looks like one and is not](#dependencies-between-groups).
- **The profile:** a missing or invalid one, or one that makes the generated
  workflow invalid.
- **Lanes:** `lanes: true` without `execution.worktree: true`, with
  `task.rollback` or `assumption_approval`, or with an open group that has no
  write area; `group_writes` or `infer_dependencies: true` without
  `lanes: true`.
- **The output directory:** one it will not overwrite (see
  [Planning again](#planning-again)).

Errors in `tasks.md` name the file and, where there is one, the line.

Two more refusals apply only to a plan without lanes with groups that do
not depend on each other, because all groups of such a run work in one tree.
Each message names two such groups and the profile key.

- **`execution.max_parallel` above 1, with tasks the engine does not run
  alone.** The groups would run at the same time, see each other's
  unfinished work in their checks and edit the same `tasks.md`. Do one of
  these: set `max_parallel` to 1 (the default); give the tasks a write
  boundary (`writes` or `protected_files`) or a `review`, which makes each run
  alone; run each group in a lane with `lanes: true`; or declare an order
  between the groups.
- **`rollback: task_start` in the profile's `task`.** A rollback puts the
  whole working tree back to where the task started. While a group waits
  for a retry, an independent group may run; the rollback before the next
  attempt would remove that group's work, and it would still count as
  succeeded. Remove `rollback`, or declare an order between the groups.

Both profiles are accepted when every open group waits for the one before it.

## Limits

- One task per group. A group too large for one agent session has to be
  split in `tasks.md`; `max_iterations` in the profile gives a group several
  tries.
- By default, dependencies are the ones `tasks.md` states. With
  `infer_dependencies` the plan also works them out, but only from write
  areas and named paths (see [Inferring dependencies](#inferring-dependencies)),
  not from the code or the prose. Either way they are between groups, not
  between single tasks.
- Without lanes, groups run one at a time and share one working tree, also
  those that do not depend on each other; see
  [What is independent and what is not](#what-is-independent-and-what-is-not).
- The prompt text is fixed apart from `instructions`.
- Markers of parallel work (`[P]` in Spec Kit) are not used, and neither is
  the prose of a Spec Kit `tasks.md` about which phases depend on which.
- The plan does not archive the change, validate the specification or land
  the run. A `final` task or you do that.
- A provider file cannot describe every format; see
  [What a provider file cannot describe](#what-a-provider-file-cannot-describe).
- No model chooses the tasks, their order or their prompts. The same inputs
  give the same files, except that a provider program may answer differently.
