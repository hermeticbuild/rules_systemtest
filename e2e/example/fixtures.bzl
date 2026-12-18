"""A dummy-like fixture type with a runner extension attached (Phase 3 e2e)."""

load("@rules_systemtest//systemtest:defs.bzl", "systemtest_fixture_rule")

# Same impl_id/inputs as the built-in `dummy`, plus //:marker_ext_decl on every instance.
dummy_with_marker = systemtest_fixture_rule(
    impl_id = "@rules_systemtest//fixtures:dummy",
    inputs = {
        "ports": "string_dict",
        "replicas": "int",
        "config": "file",
    },
    extensions = [Label("//:marker_ext_decl")],
)

# Same as `dummy_with_marker`, plus an `image` input and the imageupload extension.
# Build-level only: guards that the fixture rule serializes `imageInputs`.
dummy_with_image = systemtest_fixture_rule(
    impl_id = "@rules_systemtest//fixtures:dummy",
    inputs = {
        "ports": "string_dict",
        "replicas": "int",
        "config": "file",
        "img": "image",
    },
    extensions = [Label("//:imageupload")],
)
