load("//tools:defs.bzl", "go_test")

package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

go_test(
    name = "determinism_test",
    size = "medium",
    srcs = [
        "determinism_test.go",
        "socket_deadlock_test.go",
        "tcp_loopback_reproducible_test.go",
    ],
    # The test re-execs runsc to create/start the sandbox. It uses the default
    # systrap platform (no KVM required), so no requires-kvm tag is needed.
    data = [
        "//runsc",
    ],
    deps = [
        "//pkg/log",
        "//pkg/test/testutil",
        "//runsc/config",
        "//runsc/container",
        "//runsc/flag",
        "//runsc/specutils",
    ],
)
