package daemon

import "testing"

func TestArgvIsDaemon(t *testing.T) {
	cases := []struct {
		argv []string
		port int
		want bool
	}{
		{[]string{"/usr/bin/bkn", "serve", "--host", "127.0.0.1", "--port", "4795"}, 4795, true},
		{[]string{"/usr/bin/bkn", "serve", "--host", "127.0.0.1", "--port", "47951"}, 4795, false},
		{[]string{"bkn", "serve", "--port=4795"}, 4795, true},
		{[]string{"bkn", "serve", "--port=47951"}, 4795, false},
		{[]string{"sleep", "serve", "--port", "4795"}, 4795, false},
		{[]string{"bkn", "kv", "--port", "4795"}, 4795, false},
		{[]string{"bkn", "serve", "--port"}, 4795, false},
	}
	for _, c := range cases {
		if got := argvIsDaemon(c.argv, c.port); got != c.want {
			t.Errorf("argvIsDaemon(%v, %d) = %v, want %v", c.argv, c.port, got, c.want)
		}
	}
}
