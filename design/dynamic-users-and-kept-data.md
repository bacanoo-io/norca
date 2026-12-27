<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: MPL-2.0
-->

# Dynamic users and kept data

**Status:** built 2026-12-27 (92b7f22db8). Two fixes that it needed came before it: 33fa56d46d, 31487e007f.

This document describes who owns the files of a task that runs without a `user`, what becomes of them when another allocation takes over the data, and why it is built this way.
The code is in `helper/users/dynamic` (the IDs), `client/dynamic_users.go` (the start of a client), `client/allocrunner/dynamic_users_hook.go` (an allocation), `client/allocwatcher` and `client/allocdir` (the data).

## 1. The problem

A task of the `exec2` driver without a `user` runs as a dynamic user: the client gives it an ID of a range (`dynamic_user_min` to `dynamic_user_max`), as user and as group. No other user of the node has it, which keeps the files of the task apart from those of all others.

With `sticky` or `migrate` in the `ephemeral_disk` block, the next allocation gets the files of the one before. In the original version it did not get the user: each task was given a new ID when it started, and the ID was free when the task had ended. So the next version of a task

- could not read files that only their owner may read (mode 0600), and could not change those of mode 0644;
- could not make or replace files in the directories that the version before had made;
- failed the checks that some programs make of the owner of their data, such as PostgreSQL and Git.

A Redis read its old value and then failed to save, and with its append-only file it did not start at all. On another node the files kept the number of the old node, which there is nobody or somebody else.

## 2. The ways that were compared

| Way | What it is | For | Against |
| --- | --- | --- | --- |
| **A** the ID goes with the data | The next allocation gets the ID of each task together with its files. On another node the owner is set by the name of the task | No file is touched on the same node. Programs that check the owner work. No change of the servers | An ID is in use until the directory of the allocation is removed |
| **B** change the owner | Each file gets the new ID after the move | No reservation | A walk over all files, with rules for hard links and for setuid bits. It must go on after a crash. 100 000 files took 0.7 s, the move 3 ms |
| **C** a stable ID for each job, group and task | The servers keep a table, or the ID is a hash | Also right for paths of the host outside of the allocation | Two allocations of a group on a node share an ID, and with it the limits that the kernel counts by user. A hash collides. One range for all nodes |
| **D** a common group, or access lists | The files are open to a group that the next task is in | Small | Fails for the usual case: a file made with mode 0600 or 0644 stays closed, and checks of the owner fail |
| **E** ID-mapped mounts | The files have one owner on the disk, and the mount shows another | No ID on the disk is ever one of a process | Needs kernel 5.12 or later, by file system, so a second way is needed for the rest. The largest change |
| **F** documentation only | Name a `user` when the data is kept | Works in all cases | The user must exist on every node, and the default stays a trap |

**A is built, and F is the answer for what A cannot solve** (section 7). On the same node nothing is touched, so the risks of B do not arise. On another node the files are made anew and get an owner in any case. systemd has the same problem with `DynamicUser=`, and prefers the ID that the kept directory belongs to.

One ID for all tasks of an allocation would be simpler. But then the tasks of a group could read the secrets of each other, but for the file system rules of the driver, and they would share the limits by user.

## 3. The six rules

1. **The allocation has the IDs, not the task.** It has those of all its tasks before the first one starts, and before any file is made for them. So the token of a task and the socket of the task API belong to its user from the start.
2. **An ID is in use as long as a directory of an allocation has files of it.** It is free when the last such directory is removed, and not when the task has ended. This holds for all allocations, as a later version of the job can switch `sticky` on.
3. **An ID is taken over only when the tasks before have really ended.** The next allocation waits for the end of the old one on this node, the poststop tasks too, and not for a status that the servers may have set. When a process may be left, because it could not be stopped, neither the data nor the IDs go.
4. **The IDs go with the data, once.** A second allocation that replaces the same one gets neither.
5. **The IDs of all tasks go along,** also of tasks that the new version does not have, or that name a `user` now: files in the shared data belong to them. A rollback finds them again.
6. **On the way to another node the owner is named by its task.** The number means nothing there.

## 4. The record

The client saves one record for each allocation with dynamic users, in its state but not as a part of the state of the allocation. That one is removed when the allocation ends or does not read, while the files are still there.

| Field | Meaning |
| --- | --- |
| `Tasks` | The ID of each task, by its name. Also of tasks that only the files come from |
| `Others` | IDs that files belong to, and of which the task is not known |
| `TakenBy` | The allocation that got the data and the IDs |
| `LeftSince` | The run of the machine (its boot ID) in which a process could not be stopped |

An ID is in use when at least one record has it. Several can: the old and the new allocation both have it until the directory of the old one is removed.
IDs are handed out in turn, so one that has just become free is not used again right away. After the start of a client the next one is behind the highest that is in use.

`norca operator client-state` shows the records.

## 5. States and order in time

| State of an ID | Begins | Ends |
| --- | --- | --- |
| free | The last record with it is removed | It is given to a task |
| in use by a task | Before the first task of the allocation starts | - |
| in use by files | All tasks have ended | The directory of the allocation is removed (garbage collection), and no other allocation has it |
| kept for a process | A process could not be stopped | The next start of the machine, or later the removal of the directory |

**A new allocation on the same node, that replaces one with kept data:**

| Step | What is there when the client ends right after it | What the next client does |
| --- | --- | --- |
| 1. The tasks of the old allocation have ended | The record of the old one | Everything from here |
| 2. `TakenBy` of the old record is saved | No other allocation can get the IDs or the data | The same allocation takes them again |
| 3. The new record is saved, with all IDs of the old one | Both have the IDs | The same |
| 4. The data is moved, the shared data and then the directory of each task | A part of the files is in the new directory | The rest is moved. The files have an owner with a record in both places |
| 5. New tasks get an ID, all or none, and the record is saved | All tasks have an ID | They keep it |
| 6. The files of the tasks are made, and the tasks start | - | The allocation is restored. Its data does not move again |
| 7. The directory of the old allocation is removed, then its record | A record without a directory | The record is removed at the start |

The old record is saved first. In the other order, a client that ends between the two would leave an allocation that somebody else can still take the data of.
The files move only after both records are saved, so a file never belongs to an ID that is free.

**From another node** the old allocation is not touched. The old node writes `norca-task:<task>` as the owner name of each entry of the archive whose owner is a dynamic user, `norca-task:` when it does not know the task, and no name for all others. The new node reads it like this:

| Entry | Owner on the new node |
| --- | --- |
| Named by a task of the new or of the old version of the group | The ID that this task has here. It gets one if it has none |
| Named by any other task, or by none | `nobody` |
| No name, a number of the range of this node | `nobody`, as the number may be the user of another allocation |
| No name, any other number | The number, as before |

User and group are mapped each for itself. The names come from another node, so nothing else in them is used. The names of the tasks of the old version come from the servers.
A migration that was interrupted starts from the beginning, and the tasks keep the IDs that they had got.

**The start of a client**, before a task runs:

1. All records are read. A record without a directory and without an allocation is removed, and its IDs are free.
2. `LeftSince` of an earlier run of the machine is cleared: no process has outlived it.
3. A directory without a record, or with one that does not read, is looked at: the owners of its files tell the IDs, and what is found is saved. This is the case when the state of the client was lost.
   The driver gave the pipe of the output of a task to its user, so that one is asked first, then the files in the directories of the task. An ID in the shared data alone is kept without a task. No link is followed, and the look at each directory has a limit.
4. The allocations run.

## 6. What a user sees

| Case | ID | Files |
| --- | --- | --- |
| The task, the client or the machine starts again | The same | Stay |
| New version, reschedule or rollback on the same node, with `sticky` or `migrate` | The same | Move, with their owner |
| The same on another node, with `migrate` | A new one | Are copied, and belong to the new ID |
| Without `sticky` and `migrate` | A new one | Do not go along |

## 7. Limits

- Only drivers with dynamic users take part, which is `exec2`. When a task changes to or from another driver, or gets or loses a `user`, its new user cannot use the files of the old one.
- A file that one task of the group wrote for another one has the rights that its maker gave it.
- Paths of the host outside of the allocation are not covered. After the last directory with an ID is removed, another task can get that ID, and with it such files. A `user` is the answer there.
- An allocation without a predecessor, such as a canary, has no data and new IDs.
- On another node a task is known when the new or the old version of the group has it. Files of a task that was removed two versions ago belong to `nobody` there. On the same node they keep their owner.
- After a loss of the client state the IDs are found by the owners of a part of the files. The ID of a task that is gone can be missed; that of a task that still runs is known from its pipe.
- When the client ends in the middle of a move, and the old allocation is collected before the new one starts again, the files that had not been moved are lost, as they are with any kept data.
- The range must be large enough for the ended allocations that are not collected yet. When it is used up, a new allocation fails and says why. The client does not collect others for it.
- After a change of the range, an ID outside of the new one stays in use as long as its files are there. The log has a warning.
