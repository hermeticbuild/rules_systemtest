"""The systemtest_fixture_rule factory and SystemtestFixtureInfo provider.

A fixture type is defined once by calling this factory at the top level of a
.bzl file; it returns a Bazel `rule` that is then instantiated in BUILD files.
"""

load(":extension.bzl", "SystemtestRunnerExtensionInfo")
load(":plugin.bzl", "SystemtestPluginInfo")

SystemtestFixtureInfo = provider(
    doc = "A resolved fixture: its serialized description and runtime inputs.",
    fields = {
        "description_file": "File: <name>.fixture.json (protojson FixtureDescription)",
        "fixture_name": "str: target name; the env-var prefix for injected outputs",
        "extensions": "list[SystemtestRunnerExtensionInfo]: runner extensions attached to this fixture",
        "runfiles": "runfiles: plugin binary + extension binaries + any file/image inputs",
    },
)

# Declared-input kind -> the attr type the generated rule exposes.
_SCALAR_KINDS = {
    "string": attr.string,
    "int": attr.int,
    "bool": attr.bool,
    "string_list": attr.string_list,
    "string_dict": attr.string_dict,
}

def _rlocation(ctx, file):
    """Runfiles rlocation key for a File in the merged runfiles tree."""
    if file.short_path.startswith("../"):
        return file.short_path[len("../"):]
    return ctx.workspace_name + "/" + file.short_path

def _value_json(kind, value):
    """Encode a declared input value as a systemtest.v1.Value (protojson dict)."""
    if kind in ("string_list", "string_dict"):
        return {"str": json.encode(value)}
    if kind == "bool":
        return {"str": "true" if value else "false"}
    if kind == "int":
        # Value.int_value is an int32; protojson renders it as a JSON number.
        return {"intValue": value}

    # string
    return {"str": value}

def _sharing_json(sharing):
    scope = sharing.get("scope", "client_restricted")
    max_conn = sharing.get("max_connections", "1")
    scope_key = {
        "unrestricted": "unrestricted",
        "client_restricted": "clientRestricted",
        "single_use": "singleUse",
    }.get(scope)
    if scope_key == None:
        fail("sharing scope must be one of unrestricted/client_restricted/single_use, got %r" % scope)
    return {
        scope_key: {},
        "maximumConcurrentConnections": max_conn,
    }

def _make_fixture_impl(ctx):
    plugin = ctx.attr.plugin[SystemtestPluginInfo]
    impl_id = ctx.attr._impl_id
    if impl_id not in plugin.impl_ids:
        fail("plugin %s does not implement impl_id %s (implements %s)" %
             (ctx.attr.plugin.label, impl_id, plugin.impl_ids))

    inputs_spec = json.decode(ctx.attr._inputs_spec)

    inputs = {}
    file_inputs = []
    input_files = []
    image_inputs = []
    for name, kind in inputs_spec.items():
        if kind == "image":
            # Image inputs are an OCI layout on disk; the runfiles path is
            # passed through and an extension (imageupload) rewrites it to a
            # registry ref in Pre.
            f = getattr(ctx.file, name)
            if f == None:
                continue  # optional image input, left unset
            inputs[name] = {"str": _rlocation(ctx, f)}
            image_inputs.append(name)
            input_files.append(f)
        elif kind == "file":
            f = getattr(ctx.file, name)
            if f == None:
                continue  # optional file input, left unset
            inputs[name] = {"str": _rlocation(ctx, f)}
            file_inputs.append(name)
            input_files.append(f)
        elif kind == "file_list":
            files = getattr(ctx.files, name)
            if not files:
                continue
            inputs[name] = {"str": json.encode([_rlocation(ctx, f) for f in files])}
            file_inputs.append(name)
            input_files.extend(files)
        else:
            inputs[name] = _value_json(kind, getattr(ctx.attr, name))

    # Image inputs reach the coordinator as a raw OCI-layout runfiles path and
    # must be rewritten to a digest-pinned registry ref before leasing, or the
    # fixture description is non-hermetic and unprovisionable. That rewrite is
    # the imageupload extension's job, so a fixture with image inputs must have
    # at least one runner extension attached. (Coarse check: we can't tell at
    # analysis time that it's imageupload specifically, since extensions declare
    # what they consume only at runtime Describe.)
    if image_inputs and not ctx.attr._extensions:
        fail(("fixture %s has image inputs %s but no runner extension attached; " +
              "attach imageupload_extension (or another extension that rewrites " +
              "image inputs) via the fixture type's `extensions`") %
             (ctx.label.name, image_inputs))

    description = {
        "implId": impl_id,
        "binaryPath": _rlocation(ctx, plugin.binary) if plugin.binary else "",
        "inputs": inputs,
        "fileInputs": file_inputs,
        "imageInputs": image_inputs,
        "sharing": _sharing_json(ctx.attr.sharing),
        "name": ctx.label.name,
        "startupTimeoutSeconds": str(ctx.attr.startup_timeout_s),
        "profileId": ctx.attr.profile,
    }

    out = ctx.actions.declare_file(ctx.label.name + ".fixture.json")
    ctx.actions.write(out, json.encode_indent(description, indent = "  "))

    extensions = [e[SystemtestRunnerExtensionInfo] for e in ctx.attr._extensions]
    runfiles = ctx.runfiles(files = [out] + input_files).merge(plugin.runfiles)
    runfiles = runfiles.merge_all([e.runfiles for e in extensions])
    return [
        DefaultInfo(files = depset([out]), runfiles = runfiles),
        SystemtestFixtureInfo(
            description_file = out,
            fixture_name = ctx.label.name,
            extensions = extensions,
            runfiles = runfiles,
        ),
    ]

def systemtest_fixture_rule(impl_id, inputs = {}, extensions = []):
    """Define a fixture type. Call at .bzl top level; bind the result to a global.

    Args:
      impl_id: the fixture-kind id; the plugin must list it in impl_ids.
      inputs: dict of input name -> kind (string/int/bool/string_list/
              string_dict/file/image).
      extensions: labels of systemtest_runner_extension targets attached to
              every instance of this fixture type (so BUILD users don't repeat
              them). Not part of fixture identity.
    Returns:
      A Bazel rule.
    """
    rule_attrs = {
        "plugin": attr.label(
            mandatory = True,
            providers = [SystemtestPluginInfo],
            doc = "The systemtest_plugin implementing this fixture's impl_id.",
        ),
        "sharing": attr.string_dict(
            doc = "{'scope': ..., 'max_connections': 'N'}. Default client_restricted/1.",
        ),
        "profile": attr.string(
            doc = "Tenancy/budget profile id the coordinator resolves (credentials, " +
                  "quota, bootstrap policy). Empty = the coordinator's default profile.",
        ),
        "startup_timeout_s": attr.int(default = 300),
        # Private attrs carry the factory's parameters into analysis.
        "_impl_id": attr.string(default = impl_id),
        "_inputs_spec": attr.string(default = json.encode(inputs)),
        "_extensions": attr.label_list(
            default = extensions,
            providers = [SystemtestRunnerExtensionInfo],
        ),
    }

    for name, kind in inputs.items():
        if kind == "file":
            rule_attrs[name] = attr.label(allow_single_file = True)
        elif kind == "file_list":
            rule_attrs[name] = attr.label_list(allow_files = True)
        elif kind == "image":
            rule_attrs[name] = attr.label(allow_single_file = True)
        elif kind in _SCALAR_KINDS:
            rule_attrs[name] = _SCALAR_KINDS[kind]()
        else:
            fail("unknown input kind %r for %r" % (kind, name))

    return rule(
        implementation = _make_fixture_impl,
        attrs = rule_attrs,
        doc = "A systemtest fixture of kind %s." % impl_id,
    )
