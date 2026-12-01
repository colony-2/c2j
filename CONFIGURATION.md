# Configuration in task inputs

For recipe and extension-op examples, see the [secrets/config author guide](SECRETS_AND_CONFIG.md).

Use a whole-value template to read non-secret configuration:

```yaml
sequence:
  - id: publish
    op: command_execution
    inputs:
      env:
        RELEASE_CHANNEL: ${{ context.config.release_channel }}
      run: ./publish
```

`context.config["build.channel"]` addresses names containing dots. Values retain
JSON types and must satisfy the receiving input schema. Missing names resolve
to JSON `null`, subject to that schema. Config may appear in public
outputs, logs and history. Use `context.secrets` for credentials.

Use optional lookup with `orValue` for a fallback when the config name is absent:

```yaml
channel: '${{ context.config.?release_channel.orValue("stable") }}'
retries: '${{ context.config.?max_retries.orValue(3) }}'
dry_run: '${{ context.config.?dry_run.orValue(false) }}'
optional: '${{ context.config.?setting.orValue(null) }}'
```

Fallbacks must be literal strings (single or double quotes), numbers, booleans,
or null. For names containing dots, use
`${{ context.config[?"build.channel"].orValue("stable") }}`.
The fallback is applied inside the task before input validation, only when the
name is absent. Existing null, false, zero and empty-string values are preserved.
Provider failures still fail the task. Non-nullable inputs still reject null;
use a fallback matching the schema when the setting may be absent.

Config `orValue(null)` supplies null and keeps the input field. Secret
`orValue(null)` instead omits an optional field or environment variable; see
the [author guide](SECRETS_AND_CONFIG.md#optional-secrets-and-public-fallbacks).

## Per-job configuration

`c2j submit --config-json '{"release_channel":"test"}'` adds ordinary job values
to the start payload. These are separate from recipe inputs. Values on the job
override the existing configuration provider's value for the name; removing a
job key reveals the provider value again (owning cell before tenant when the
provider supplies both), or the reference fallback if it is missing there too.

Only a recipe node with its own explicit grant can change this map during a run:

```yaml
- id: switch-channel
  op: job_config_set
  perms: {job_config_set: true}
  inputs:
    set: {release_channel: stable}
    remove: [temporary_setting]
```

The op records the delta on its normal task outcome. Later tasks see the
change; replay consumes the recorded outcome and never runs the op again.
The grant is not inherited, and ordinary inputs or review answers do not write
config. Do not put secrets, permission settings, or reserved references here.
Values and changes remain visible under the existing chapter permissions.

`c2j restart JOB --scope SCOPE --request-id KEY --config-json '{"release_channel":"canary"}'`
starts new work with the job config reconstructed at the chosen boundary plus
the override. Completed work keeps its recorded inputs and outputs. Restarting
the same scope again without an override discards the override for the replaced
continuation. Overrides are allowed only at logical recipe boundaries. A restart
at the submission boundary (`--chapter 0` or `--scope c2j:submission`) uses the
original persisted start config and rejects overrides before creating a job.
Scheduler client-payload updates do not change job config on resume or restart.
There is no live config edit command.

c2j serializes references as
`{"$c2j_ref":{"kind":"config","name":"release_channel"}}`. Declared recipe
inputs also carry a `type` constraint when forwarded; optional lookups carry
a `default` JSON scalar. These reserved objects
remain in submitted inputs and task hashes. The live task wrapper resolves a
separate input copy through `TaskContext.GetConfiguration`; cached tasks make
no reads. The outcome records the used names, JSON values and snapshot revision
under `configuration`, rather than storing the whole tenant snapshot. Absent
names are recorded in `missing`; per-input fallbacks remain in the task input
references, so two inputs can use different fallbacks for the same absent name.

JobDB owns caching behind that API. c2j does not seed its base configuration
from replayed outcomes. JobDB caches the first successful
snapshot for the live job execution and starts fresh on resume. Successive tasks
use that snapshot through `TaskContext.GetConfiguration`. Within a task c2j
resolves all references from one API snapshot.

References can be forwarded through recipe, include and child inputs. Child
inputs marked for forwarding remain unresolved until the child executes.
References cannot be interpolated, transformed, inspected, or used directly in
`when`, state transitions, selectors, work enumeration or other recipe routing.
To branch on config, run an ordinary op that accepts the reference and returns
its resolved value. Route using that task's output; replay then preserves the
recorded decision even if config changes.

Extension manifest resolution, configuration resolution, tool installation and
secret preparation happen inside the consuming task, only on a cache miss.
Preparation currently shares the execution timeout. Successful outcomes include
`preparation_ms`, tool `setup` diagnostics and resolved `extension` metadata.
Failures returned by the worker attach preparation metadata as the outcome
artifact `_c2j/preparation.json`; a process crash or runtime timeout before the
worker returns may prevent that artifact from being recorded.

There are no separate config-recording, extension-resolution or setup tasks.
This execution format targets fresh databases; no old-history compatibility
path is provided. A future JobDB preparation phase can move preparation outside
the execution timeout without changing reference authoring.
