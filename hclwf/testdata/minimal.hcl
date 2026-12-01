workflow "min" {
  on "push" {}
  job "a" {
    runs_on = "ubuntu-latest"
    step { run = "echo hi" }
  }
  job "b" {
    needs   = "a"
    runs_on = ["x"]
    step { uses = "actions/checkout@v4" }
  }
}
