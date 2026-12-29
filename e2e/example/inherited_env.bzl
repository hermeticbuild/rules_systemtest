"""Writes the names of the env variables a target inherits from the host."""

def _inherited_env_impl(ctx):
    out = ctx.actions.declare_file(ctx.label.name + ".txt")
    names = ctx.attr.target[RunEnvironmentInfo].inherited_environment
    ctx.actions.write(out, "".join([name + "\n" for name in names]))
    return [DefaultInfo(files = depset([out]))]

inherited_env = rule(
    implementation = _inherited_env_impl,
    attrs = {
        "target": attr.label(mandatory = True, providers = [RunEnvironmentInfo]),
    },
)
