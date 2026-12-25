# Working on Digdag

Read the [behavior contracts](governance/README.md) before a refactor or port. Start with the goals table and follow **every affected behavior**, not just the module being edited.

- State what the change simplifies, which contract IDs apply and what a user must still observe. Distinguish local `run` from server execution.
- Keep the Java architecture and supported backends intact. The [Go portability boundary](governance/README.md#portability-boundary) is not permission to remove Java features or start a rewrite.
- Follow the [decision rules](governance/README.md#change-decisions) if evidence is missing or conflicts. Do not relax a contract, fixture or expected result to pass a refactor.
- Run `python3 governance/check.py` from the repository root. If it reports [drift](governance/README.md#governance-check), stop and review it separately; do not refresh the baseline as part of a refactor.
- Use the [focused checks](governance/README.md#verification) and [development setup](README.md#development). Report the cases actually run, mode/backend, results and remaining gaps. A static check or a skipped test is not execution evidence.
