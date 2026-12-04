module github.com/hasangenc0/bordo/cli

go 1.22

require (
	github.com/hasangenc0/bordo/build v0.0.0
	github.com/spf13/cobra v1.8.1
	golang.org/x/term v0.20.0
	gopkg.in/yaml.v3 v3.0.1
	nhooyr.io/websocket v1.8.17
)

require (
	github.com/inconshreveable/mousetrap v1.1.0 // indirect
	github.com/spf13/pflag v1.0.5 // indirect
	golang.org/x/sys v0.20.0 // indirect
)

replace github.com/hasangenc0/bordo/build => ../build
