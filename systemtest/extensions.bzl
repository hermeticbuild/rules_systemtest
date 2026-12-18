"""bzlmod extension that configures the registry used by the imageupload extension.

    # MODULE.bazel (root module; wins over any company-wide module's tag)
    systemtest = use_extension("@rules_systemtest//systemtest:extensions.bzl", "systemtest")
    systemtest.registry(
        url = "registry.example.com",
        repository_prefix = "ci/systemtest",
    )
    use_repo(systemtest, "systemtest_config")

It generates `@systemtest_config` with a `registry.json` that `imageupload_extension`
ships in its runfiles. Credentials are not configured here (v1): the extension
authenticates with the ambient docker keychain (~/.docker/config.json and its
credential helpers).
"""

_registry = tag_class(
    attrs = {
        "url": attr.string(
            mandatory = True,
            doc = "Registry endpoint as host[:port], without a scheme.",
        ),
        "repository_prefix": attr.string(
            doc = "Path prepended to every repository name pushed, e.g. `ci/systemtest`.",
        ),
        "insecure": attr.bool(
            default = False,
            doc = "Allow plain-HTTP access to the registry.",
        ),
    },
    doc = "Declares the registry that image inputs are pushed to.",
)

def _config_repo_impl(rctx):
    rctx.file("registry.json", json.encode_indent({
        "url": rctx.attr.url,
        "repository_prefix": rctx.attr.repository_prefix,
        "insecure": rctx.attr.insecure,
    }) + "\n")
    rctx.file("BUILD.bazel", """\
package(default_visibility = ["//visibility:public"])

exports_files(["registry.json"])

filegroup(
    name = "registry",
    srcs = ["registry.json"],
)
""")

systemtest_config_repo = repository_rule(
    implementation = _config_repo_impl,
    attrs = {
        "url": attr.string(),
        "repository_prefix": attr.string(),
        "insecure": attr.bool(),
    },
    doc = "Generates the registry.json config repo.",
)

def _select_registry(mctx):
    """Returns the winning registry tag, or None.

    Precedence: the root module's tag. Two root tags is an error. Otherwise the
    first non-root module that sets it wins (mctx.modules is in a deterministic
    breadth-first order from the root), with a warning when several do.
    """
    root = []
    others = []
    for mod in mctx.modules:
        for tag in mod.tags.registry:
            if mod.is_root:
                root.append(tag)
            else:
                others.append((mod.name, tag))
    if len(root) > 1:
        fail("systemtest.registry may be set at most once by the root module (found %d)" % len(root))
    if root:
        return root[0]
    if len(others) > 1:
        # buildifier: disable=print
        print("WARNING: systemtest.registry set by multiple non-root modules (%s); using %s's. Set it in the root module to override." % (
            ", ".join([n for n, _ in others]),
            others[0][0],
        ))
    if others:
        return others[0][1]
    return None

def _systemtest_impl(mctx):
    tag = _select_registry(mctx)

    # With no tag the repo still exists (so labels resolve) but has an empty url;
    # imageupload then fails with a clear error only if an image input is used.
    systemtest_config_repo(
        name = "systemtest_config",
        url = tag.url if tag else "",
        repository_prefix = tag.repository_prefix.strip("/") if tag else "",
        insecure = tag.insecure if tag else False,
    )
    return mctx.extension_metadata(
        root_module_direct_deps = ["systemtest_config"],
        root_module_direct_dev_deps = [],
    )

systemtest = module_extension(
    implementation = _systemtest_impl,
    tag_classes = {"registry": _registry},
    doc = "Configures rules_systemtest (currently: the image registry).",
)
