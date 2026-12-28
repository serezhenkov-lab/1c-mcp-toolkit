// toolkit-agent runs in the interactive user's RDP session. No service,
// listener, background installation or changes to the platform's policies.
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"toolkit-proxy/internal/rdplaunch"
	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpops"
)

func main() {
	if e := run(); e != nil {
		fmt.Fprintln(os.Stderr, "Toolkit RDP: проверьте действие, профиль, доверие и незавершённые операции.")
		os.Exit(1)
	}
}
func run() error {
	if len(os.Args) == 2 && os.Args[1] == "--dbgs-console" {
		return rdplaunch.RunDebugConsole()
	}
	listLocal := flag.Bool("local-targets", false, "локально показать идентификаторы зарегистрированных тестовых баз для выбора разрешений")
	pc := flag.Bool("pc", false, "профиль на ПК с GoProxy")
	initProfile := flag.Bool("init", false, "создать удостоверение владельца")
	show := flag.Bool("public", false, "показать только открытый сертификат")
	check := flag.Bool("check", false, "проверить наличие незавершённых операций перед обновлением")
	peer := flag.String("peer", "", "псевдоним терминала на ПК")
	trust := flag.String("trust", "", "открытый сертификат второй стороны в base64")
	fingerprint := flag.String("fingerprint", "", "подтверждённый по независимому каналу отпечаток SHA-256")
	revoke := flag.Bool("revoke", false, "отозвать доверие локально")
	review := flag.String("review", "", "снять блокировку после ручной сверки конкретного неизвестного исхода")
	confirmed := flag.Bool("confirmed", false, "оператор сверил эффект и состояние задания")
	tray := flag.Bool("tray", false, "открыть видимый агент в сеансе Windows")
	flag.Parse()
	n := 0
	for _, set := range []bool{*listLocal, *initProfile, *show, *check, *trust != "", *revoke, *review != "", *tray} {
		if set {
			n++
		}
	}
	if n > 1 || flag.NArg() != 0 || *confirmed != (*review != "") || (*fingerprint != "") != (*trust != "") {
		return rdplink.ErrDenied
	}
	if *listLocal {
		rows, e := rdplaunch.LocalTargets()
		if e != nil {
			return e
		}
		return json.NewEncoder(os.Stdout).Encode(rows)
	}
	if *check {
		dir, e := rdplink.ProfileDir(*pc)
		if e != nil {
			return e
		}
		pending, e := rdpops.Unresolved(dir)
		if e != nil || pending > 0 {
			return errors.New("unresolved")
		}
		fmt.Println("ok")
		return nil
	}
	if !*pc && *peer != "" {
		return rdplink.ErrDenied
	}
	if !*pc {
		*peer = "pc"
	}
	p, e := rdplink.OpenProfile(*pc, *initProfile)
	if e != nil {
		return e
	}
	switch {
	case *initProfile || *show:
		fmt.Println("SHA-256", rdplink.Fingerprint(p.DER()))
		fmt.Println(base64.StdEncoding.EncodeToString(p.DER()))
	case *trust != "":
		return p.Trust(*peer, *trust, strings.ToLower(*fingerprint))
	case *revoke:
		return p.Revoke(*peer)
	case *review != "":
		partner, e := p.Peer(*peer)
		if e != nil {
			return e
		}
		return rdpops.Review(p.Dir, partner.PairID(), *review)
	case *pc:
		return rdplink.ErrDenied
	default:
		return runDesktop(context.Background(), p, *tray)
	}
	return nil
}
