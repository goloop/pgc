package pg

import (
	"bufio"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// Resolve file credentials at connection time, after any changes to the
// selected role or database and without retaining entries for other targets.
func (cfg Config) password() (string, error) {
	if cfg.Password != "" {
		return cfg.Password, nil
	}
	name := cfg.Passfile
	if name == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", nil
		}
		name = filepath.Join(home, ".pgpass")
	}
	info, err := os.Stat(name)
	if errors.Is(err, os.ErrNotExist) && cfg.Passfile == "" {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("pg: password file must be a private regular file")
	}
	f, err := os.Open(name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	// Check the permissions of the open file, even if the path changed
	// between the regular-file check and Open.
	info, err = f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
		return "", errors.New("pg: password file must be a private regular file")
	}
	want := [4]string{cfg.Host, strconv.Itoa(int(cfg.Port)), cfg.Database, cfg.User}
	sc := bufio.NewScanner(f)
lines:
	for sc.Scan() {
		line := sc.Text()
		if line == "" || line[0] == '#' {
			continue
		}
		for i, target := range want {
			field, rest, ok := passwordField(line)
			if !ok {
				continue lines
			}
			if !strings.HasPrefix(line, "*:") && field != target && !(i == 0 && strings.HasPrefix(target, "/") && field == "localhost") {
				continue lines
			}
			line = rest
		}
		if strings.IndexByte(line, 0) >= 0 {
			return "", errors.New("pg: invalid password file entry")
		}
		return strings.NewReplacer("\\:", ":", "\\\\", "\\").Replace(line), nil
	}
	return "", sc.Err()
}

func passwordField(line string) (string, string, bool) {
	var b strings.Builder
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case ':':
			return b.String(), line[i+1:], true
		case '\\':
			i++
			if i == len(line) {
				return "", "", false
			}
		}
		b.WriteByte(line[i])
	}
	return "", "", false
}
