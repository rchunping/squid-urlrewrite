package main
// CGO_ENABLED=0 go build -o squid-urlrewrite -ldflags "-s -w" --tags static_all ./*.go

import (
	"bufio"
	"fmt"
	"os/signal"
	"syscall"
	//"io/ioutil"
	"log"
	"log/syslog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

type actionType int

const (
	REWRITE actionType = iota
	REDIRECT
	REDIRECT_301
)

type RewritePattern struct {
	Pattern *regexp.Regexp
	Target  string
	Type    actionType
}

var (
	PROG_PATH          string
	rewriter_exit_chan chan int    = make(chan int, 1)
	response_chan      chan string = make(chan string, 1024*10)
	config_paths       []string
	signal_hup_chan    chan os.Signal = make(chan os.Signal, 1)
	stdin_line_chan    chan string    = make(chan string, 100)
	defaultTag         string
	// An optional string to be matched against squid's 1'st extra argument
	patternsByTag      map[string][]RewritePattern = make(map[string][]RewritePattern, 0)
)

func parseRewritePatterns() (count uint, isDebug bool) {

	count = 0
	isDebug = false
	tag := ""

	for _, f := range config_paths {
		fp, err := os.Open(f)
		if err != nil {
			continue
		} else {
			log.Printf("use configure file: %s", f)
		}
		defer fp.Close()

		scanner := bufio.NewScanner(fp)
		lineno := 0
		for scanner.Scan() {
			line := scanner.Text()
			line = strings.TrimSpace(line)
			lineno++

			if line == "" {
				continue
			}
			if line[0] == '#' {
				continue
			}

			// Split by space, preserving double-quoted parts
			quoted := false
			fs := strings.FieldsFunc(line, func(r rune) bool {
				if r == '"' {
					quoted = !quoted
				}
				return !quoted && r == ' '
			})

			if len(fs) == 2 {
				switch fs[0] {
				case "loglevel":
					if strings.Trim(fs[1], "\"") == "debug" {
						isDebug = true
					}
				case "default_tag":
					defaultTag = strings.Trim(fs[1], "\"")
				}
				continue
			}

			rp := RewritePattern{}
			tag = defaultTag

			if len(fs) != 3 || !(fs[0] == "rewrite" || fs[0] == "redirect") {
				if len(fs) == 4 && (fs[1] == "rewrite" || fs[1] == "redirect") {
					tag = strings.Trim(fs[0], "\"")
					fs = fs[1:]
				} else {
					log.Printf("configure parse error: %s:%d : %s", f, lineno, "format error")
					os.Exit(1)
				}
			}
			if isDebug {
				fmt.Printf("\"%v\": %v \"%v\" >> \"%v\"\n", tag, fs[0], fs[1], fs[2])
			}


			if reg, err := regexp.Compile(strings.Trim(fs[1], "\"")); err == nil {
				rp.Pattern = reg
				rp.Target = strings.Trim(fs[2], "\"")

				if fs[0] == "rewrite" {
					rp.Type = REWRITE
				} else {
					rp.Type = REDIRECT

					if len(strings.Trim(fs[2], "\"")) >= 4 {
						n := strings.Trim(fs[2], "\"")[0:4]
						if n == "301;" || n == "302;" {
							rp.Target = strings.Trim(fs[2], "\"")[4:]
						}
						if n == "301;" {
							rp.Type = REDIRECT_301
						}
					}
				}

				if _, ok := patternsByTag[tag]; !ok {
					patternsByTag[tag] = make([]RewritePattern, 0)
				}

				patternsByTag[tag] = append(patternsByTag[tag], rp)
				count++

			} else {
				log.Printf("configure regexp parse error: %s:%d : %s", f, lineno, err.Error())
				os.Exit(1)
			}

		}

		if err := scanner.Err(); err != nil {
			log.Printf("reading configure file error: %s <%s>", err.Error(), f)
			os.Exit(1)
		}

	}

	return
}

func isInt(s string) bool {
	_, err := strconv.Atoi(s)
	return err == nil
}

func AddResponse(s string) {
	response_chan <- s
}
func WriterResponseLines() {
	out := bufio.NewWriter(os.Stdout)
	for {
		line := <-response_chan
		out.WriteString(line)
		out.WriteString("\n")
		out.Flush()
	}
}

func doRewriter(id, url string, isDebug bool, extra string) {

	sep := " "
	if id == "" {
		sep = ""
	}

	rurl := ""

	var matched RewritePattern

	// Tagged patterns must be compared against matched tag
	for _, rwp := range patternsByTag[extra] {
		ms := rwp.Pattern.FindStringSubmatch(url)

		if len(ms) > 0 {
			rurl = rwp.Target

			for i, s := range ms {
				rurl = strings.Replace(rurl, fmt.Sprintf("$%d", i), s, -1)
			}

			matched = rwp
			break
		}
	}

	// Untagged patterns must be compared against any tag
	if rurl == "" {
		for _, rwp := range patternsByTag[""] {
			ms := rwp.Pattern.FindStringSubmatch(url)

			if len(ms) > 0 {
				rurl = rwp.Target

				for i, s := range ms {
					rurl = strings.Replace(rurl, fmt.Sprintf("$%d", i), s, -1)
				}

				matched = rwp
				break
			}
		}
	}

	if rurl == "" {
		AddResponse(fmt.Sprintf("%s%sERR", id, sep))
		if isDebug {
			log.Printf("[nochange] %s -> - :: %s", url, extra)
		}
	} else {
		// fix '"' in rurl
		rurl = strings.Replace(rurl, "\"", "%22", -1)

		if matched.Type == REWRITE {
			AddResponse(fmt.Sprintf("%s%sOK rewrite-url=\"%s\"", id, sep, rurl))
			if isDebug {
				log.Printf("[rewrite] %s -> %s :: %s", url, rurl, extra)
			}
		} else {
			s30X := "302"
			if matched.Type == REDIRECT_301 {
				s30X = "301"
			}

			AddResponse(fmt.Sprintf("%s%sOK status=%s url=\"%s\"", id, sep, s30X, rurl))
			if isDebug {
				log.Printf("[redirect] %s -> %s :: %s", url, rurl, extra)
			}
		}
	}

}

func StartRewriter() {

	count, isDebug := parseRewritePatterns()

	log.Printf("got %d rewrite rules.", count)

	var line string

scanloop:
	for {

		select {
		case line = <-stdin_line_chan:
		case <-signal_hup_chan:
			log.Printf("got SIGHUP to reload configure.")
			break scanloop
		}

		line = strings.TrimSpace(line)

		id := ""
		url := ""
		extra := ""

		fs := strings.Fields(line)

		concurrency := false
		// old-URL  ip-address/fqdn %lp
		if len(fs) >= 3 && isInt(fs[0]) {
			concurrency = true
			id = fs[0]
			url = fs[1]
			extra = fs[2]
		} else if len(fs) == 2 {
			url = fs[0]
			extra = fs[1]
		} else if len(fs) == 1 {
			url = fs[0]
		}

		if concurrency {
			go doRewriter(id, url, isDebug, extra)
		} else {
			doRewriter(id, url, isDebug, extra)
		}
	}

	// exit rewriter
	log.Printf("stop rewriter")
	rewriter_exit_chan <- 1
}

func main() {
	PROG_PATH, _ = filepath.Abs(filepath.Dir(os.Args[0]))

	//log.SetOutput(os.Stderr) // it's default
	if _slog, err := syslog.New(syslog.LOG_DEBUG, "squid-urlrewrite"); err == nil {
		log.SetOutput(_slog)
	}

	config_paths = []string{
		strings.TrimRight(PROG_PATH, "/") + "/squid-urlrewrite.conf",
		"/usr/local/etc/squid-urlrewrite.conf",
		"/etc/squid-urlrewrite.conf",
	}

	// catch SIGHUP to reload configure
	signal.Notify(signal_hup_chan, syscall.SIGHUP)

	go WriterResponseLines()

	// scan stdin line by line
	inscanner := bufio.NewScanner(os.Stdin)
	go func() {
		for inscanner.Scan() {
			stdin_line_chan <- inscanner.Text()
		}
		err := inscanner.Err()
		if err != nil {
			log.Printf("reading stdin error: %s", err.Error())
			os.Exit(1)
		}
		log.Printf("exit.")
		os.Exit(0)
	}()

	rewriter_exit_chan <- 1
	for {
		// restart rewriter
		<-rewriter_exit_chan
		log.Printf("start rewriter")
		go StartRewriter()
	}
}
