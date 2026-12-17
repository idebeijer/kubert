{
  lib,
  buildGoModule,
  installShellFiles,
  stdenv,
  versionCheckHook,
  writableTmpDirAsHomeHook,
  rev ? "unknown",
  lastModifiedDate ? "19700101000000",
}:

let
  d = lastModifiedDate;
  date = "${builtins.substring 0 4 d}-${builtins.substring 4 2 d}-${builtins.substring 6 2 d}T${builtins.substring 8 2 d}:${builtins.substring 10 2 d}:${builtins.substring 12 2 d}Z";
in
buildGoModule (finalAttrs: {
  pname = "kubert";
  version = "${lib.fileContents ./version.txt}-unstable-${builtins.substring 0 10 date}";

  __structuredAttrs = true;

  src = lib.fileset.toSource {
    root = ../.;
    fileset = lib.fileset.unions [
      ../go.mod
      ../go.sum
      ../main.go
      ../cmd
      ../internal
      ../pkg
    ];
  };

  # CI fixes this on Dependabot PRs; otherwise copy it from the failed Nix check.
  vendorHash = "sha256-JAaJqrT3Oy7VH9KKs32CGqPU3Hvo8OKR2FIjyFBFUZg=";

  ldflags = [
    "-s"
    "-w"
    "-X github.com/idebeijer/kubert/pkg/versions.Version=${finalAttrs.version}"
    "-X github.com/idebeijer/kubert/pkg/versions.Commit=${rev}"
    "-X github.com/idebeijer/kubert/pkg/versions.Date=${date}"
    "-X github.com/idebeijer/kubert/pkg/versions.BuiltBy=nix"
  ];

  nativeBuildInputs = [
    installShellFiles
    writableTmpDirAsHomeHook
  ];

  postInstall = lib.optionalString (stdenv.buildPlatform.canExecute stdenv.hostPlatform) ''
    installShellCompletion --cmd kubert \
      --bash <($out/bin/kubert completion bash) \
      --zsh <($out/bin/kubert completion zsh) \
      --fish <($out/bin/kubert completion fish)
  '';

  doInstallCheck = true;
  nativeInstallCheckInputs = [ versionCheckHook ];
  versionCheckProgramArg = "version";
  # versionCheckHook clears the environment, and kubert needs $HOME.
  versionCheckKeepEnvironment = [ "HOME" ];

  meta = {
    description = "Alternative to kubectx and kubens with context isolation, multi-cluster execution and more";
    homepage = "https://github.com/idebeijer/kubert";
    license = lib.licenses.mit;
    mainProgram = "kubert";
  };
})
