package utils

import "strings"

// SplitRpcHosts splits --rpchost values on the commas that separate hosts,
// leaving commas inside a prefix's parentheses alone, so
// "group(a,-default)http://x,http://y" yields two hosts.
func SplitRpcHosts(values []string) []string {
	hosts := []string{}

	for _, value := range values {
		depth, start := 0, 0

		for i, c := range value {
			switch c {
			case '(':
				depth++
			case ')':
				if depth > 0 {
					depth--
				}
			case ',':
				if depth == 0 {
					hosts = appendHost(hosts, value[start:i])
					start = i + 1
				}
			}
		}

		hosts = appendHost(hosts, value[start:])
	}

	return hosts
}

func appendHost(hosts []string, host string) []string {
	if host = strings.TrimSpace(host); host != "" {
		hosts = append(hosts, host)
	}

	return hosts
}
