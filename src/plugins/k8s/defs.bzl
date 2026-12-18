"""k8s_fixture: a fixture provisioned on a Kubernetes cluster.

    load("@rules_systemtest_src//plugins/k8s:defs.bzl", "k8s_fixture")

This lives in the rules_systemtest_src module (not rules_systemtest) because it
names the k8s plugin and the k8s port-forward runner extension, both built from
source here; rules_systemtest cannot depend on that module.
"""

load("@rules_systemtest//systemtest:defs.bzl", "systemtest_fixture_rule")

# The fixture type. The runner extension is attached to every instance so the
# systemtest.k8s_tunnel/v1 output is port-forwarded for the test.
_k8s = systemtest_fixture_rule(
    impl_id = "@rules_systemtest//fixtures:k8s",
    inputs = {
        "manifest": "file",
        "endpoints": "string",
    },
    extensions = [Label("//extensions/k8s:ext")],
)

def k8s_fixture(name, manifest, endpoints, plugin = Label("//plugins/k8s:k8s"), **kwargs):
    """Applies a manifest to a cluster and exposes services to the test.

    Each instance is provisioned in its own freshly-created namespace, which is
    deleted on teardown; the namespace is not configurable.

    Args:
      name: target name; the env-var prefix for injected endpoints.
      manifest: (multi-document) YAML/JSON file to server-side-apply.
      endpoints: list of {"name": ..., "target": "svc/<name>" | "pod/<name>",
              "remote_port": <int>} dicts: the services/ports exposed to the test.
      plugin: the systemtest_plugin implementing the k8s impl_id.
      **kwargs: forwarded (e.g. sharing, startup_timeout_s, visibility, tags).
    """
    if not endpoints:
        fail("k8s_fixture %s: endpoints must be non-empty" % name)
    for e in endpoints:
        for k in ("name", "target", "remote_port"):
            if k not in e:
                fail("k8s_fixture %s: endpoint %r is missing %r" % (name, e, k))
    _k8s(
        name = name,
        manifest = manifest,
        endpoints = json.encode(endpoints),
        plugin = plugin,
        **kwargs
    )
