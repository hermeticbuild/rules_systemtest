"""imageupload_extension: the imageupload runner extension, wired to @systemtest_config."""

load(":extension.bzl", "SystemtestRunnerExtensionInfo")

def _rlocation(ctx, file):
    if file.short_path.startswith("../"):
        return file.short_path[len("../"):]
    return ctx.workspace_name + "/" + file.short_path

def _imageupload_extension_impl(ctx):
    cfg = ctx.file._config
    runfiles = ctx.runfiles(files = [ctx.executable.binary, cfg]).merge(
        ctx.attr.binary[DefaultInfo].default_runfiles,
    )
    return [
        DefaultInfo(runfiles = runfiles),
        SystemtestRunnerExtensionInfo(
            name = ctx.label.name,
            binary = ctx.executable.binary,
            args = ["serve-runner-ext", "--registry-config=" + _rlocation(ctx, cfg)],
            consumes = [],
            runfiles = runfiles,
        ),
    ]

imageupload_extension = rule(
    implementation = _imageupload_extension_impl,
    attrs = {
        "binary": attr.label(
            mandatory = True,
            executable = True,
            cfg = "target",
            doc = "The imageupload binary, e.g. " +
                  "@rules_systemtest_src//extensions/imageupload/cmd:imageupload.",
        ),
        "_config": attr.label(
            default = Label("@systemtest_config//:registry.json"),
            allow_single_file = True,
        ),
    },
    doc = "A SystemtestRunnerExtensionInfo for imageupload: always-on (consumes " +
          "nothing), with the bzlmod-configured registry.json in its runfiles and " +
          "passed as --registry-config. Attach it to fixtures that take image inputs.",
)
