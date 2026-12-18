"""The systemtest_runner_extension rule.

A runner extension is a process the runner spawns (one per fixture or per
test) and drives over fd 3/4 to bracket the test: it can rewrite a fixture
description before leasing and inject env/endpoints when the test begins.
"""

SystemtestRunnerExtensionInfo = provider(
    doc = "A runner extension: the binary the runner spawns and what it consumes.",
    fields = {
        "name": "str: target name; identifies the extension in logs/errors",
        "binary": "File: the extension executable",
        "args": "list[str]: argv passed to the binary (selects the subcommand)",
        "consumes": "list[str]: exact output-schema tokens this extension consumes",
        "runfiles": "runfiles: the extension binary's runtime deps",
    },
)

def _systemtest_runner_extension_impl(ctx):
    runfiles = ctx.runfiles(files = [ctx.executable.binary]).merge(
        ctx.attr.binary[DefaultInfo].default_runfiles,
    )
    return [
        DefaultInfo(runfiles = runfiles),
        SystemtestRunnerExtensionInfo(
            name = ctx.label.name,
            binary = ctx.executable.binary,
            args = ctx.attr.args,
            consumes = ctx.attr.consumes,
            runfiles = runfiles,
        ),
    ]

systemtest_runner_extension = rule(
    implementation = _systemtest_runner_extension_impl,
    attrs = {
        "binary": attr.label(
            mandatory = True,
            executable = True,
            cfg = "target",
            doc = "The extension executable spawned by the runner.",
        ),
        "consumes": attr.string_list(
            doc = "Exact output-schema tokens (e.g. \"systemtest.k8s_tunnel/v1\") " +
                  "this extension consumes. Must match what the binary reports in Describe.",
        ),
        "args": attr.string_list(
            default = ["serve-runner-ext"],
            doc = "Arguments passed to the binary.",
        ),
    },
    doc = "Declares a runner extension.",
)
