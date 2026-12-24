{
  pkgs,
  ...
}:
{
  packages = with pkgs; [
    go
    gofumpt
    golines
    restic
  ];

  # Made-up volumes, no login: `go run .` then http://127.0.0.1:8080
  env.VOLSYNC_UI_DEMO = "true";
}
