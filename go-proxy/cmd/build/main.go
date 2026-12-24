// Command build packages the Windows proxy with the local Toolkit build time.
package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func buildNumber(t time.Time) string {
	const months = "JFMAYULGSOND"
	const hours = "ABCDEFGHJKLMNPQRSTUVWXYZ"
	return fmt.Sprintf("%02d.%c%02d.%c%02d", t.Year()%100, months[t.Month()-1], t.Day(), hours[t.Hour()], t.Minute())
}

func main() {
	dir := flag.String("out-dir", "../build", "output directory")
	flag.Parse()
	if flag.NArg() != 0 {
		log.Fatal("usage: go run ./cmd/build [-out-dir directory]")
	}
	now := time.Now()
	if now.Year() < 2000 || now.Year() > 2099 {
		log.Fatal("Toolkit requires a year in 2000..2099")
	}
	version := buildNumber(now)
	name := "toolkit-proxy__" + strings.ReplaceAll(version, ".", "_") + ".exe"
	output := filepath.Join(*dir, name)
	if err := os.MkdirAll(*dir, 0755); err != nil {
		log.Fatal(err)
	}
	cmd := exec.Command("go", "build", "-trimpath", "-ldflags", "-s -w -X main.proxyBuild="+version, "-o", output, ".")
	cmd.Env = append(os.Environ(), "GOOS=windows", "GOARCH=amd64", "CGO_ENABLED=0")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		log.Fatal(err)
	}
	fmt.Println(output)
}
