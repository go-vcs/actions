workflow "ci" {
  run_name = "build"

  on "push" {
    branches    = ["main", "release/**"]
    tags_ignore = ["v*"]
  }
  on "pull_request" {
    types = ["opened", "synchronize"]
    paths = ["**.go"]
  }
  on "workflow_dispatch" {
    input "level" {
      description = "log level"
      required    = true
      default     = "info"
      type        = "choice"
      options     = ["info", "debug"]
    }
  }
  on "schedule" {
    cron = ["0 3 * * 1"]
  }

  env = {
    GOFLAGS = "-mod=mod"
    VERSION = 1.10
  }
  permissions = {
    contents      = "read"
    pull-requests = "write"
  }
  concurrency {
    group              = "ci"
    cancel_in_progress = true
  }
  defaults {
    shell             = "bash"
    working_directory = "src"
  }

  job "build" {
    name              = "Build"
    runs_on           = ["self-hosted", "linux"]
    timeout_minutes   = 30
    continue_on_error = false
    environment       = "prod"
    permissions       = "read-all"
    container {
      image = "golang:1.27"
      credentials {
        username = "bot"
        password = "s3cret"
      }
      env     = { A = "b" }
      ports   = [80, "8080:80"]
      volumes = ["/a:/b"]
      options = "--cpus 1"
    }
    service "db" {
      image = "postgres"
      ports = [5432]
    }
    outputs = { v = "x" }
    strategy {
      fail_fast    = false
      max_parallel = 2
      matrix = {
        os      = ["linux", "macos"]
        go      = [1.26, 1.27]
        include = [{ os = "windows", go = 1.27 }]
        exclude = [{ os = "macos", go = 1.26 }]
      }
    }
    step "checkout" {
      name = "Checkout"
      uses = "actions/checkout@v4"
      with = { fetch-depth = 0 }
    }
    step {
      name = "Test"
      run  = <<-EOT
        go test ./... && echo $${HOME}
        echo "%%{x}"
      EOT
      shell             = "bash"
      working_directory = "sub"
      env               = { X = "1" }
      timeout_minutes   = 5
      continue_on_error = true
    }
  }
  job "deploy" {
    needs   = ["build"]
    uses    = "org/repo/.github/workflows/d.yml@main"
    with    = { env = "prod" }
    secrets = "inherit"
  }
}
