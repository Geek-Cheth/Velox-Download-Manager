package nativehost

import (
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
	"unicode/utf16"
)

// PowerShell 5.1 expects -EncodedCommand to contain UTF-16LE without a BOM.
func encodePowerShellCommand(script string) string {
	units := utf16.Encode([]rune(script))
	data := make([]byte, 2*len(units))
	for i, unit := range units {
		binary.LittleEndian.PutUint16(data[2*i:], unit)
	}
	return base64.StdEncoding.EncodeToString(data)
}

func quoteWindowsArg(s string) string {
	if s == "" {
		return `""`
	}
	var b strings.Builder
	b.WriteByte('"')
	backslashes := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' {
			backslashes++
			continue
		}
		if c == '"' {
			for j := 0; j < backslashes*2+1; j++ {
				b.WriteByte('\\')
			}
			b.WriteByte('"')
			backslashes = 0
			continue
		}
		for j := 0; j < backslashes; j++ {
			b.WriteByte('\\')
		}
		backslashes = 0
		b.WriteByte(c)
	}
	for j := 0; j < backslashes*2; j++ {
		b.WriteByte('\\')
	}
	b.WriteByte('"')
	return b.String()
}

func psSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func win32ProcessScript(bin string, args []string, logPath string) string {
	if logPath != "" {
		args = append(slices.Clone(args), "--log-file", logPath)
	}
	parts := make([]string, 0, 1+len(args))
	parts = append(parts, quoteWindowsArg(bin))
	for _, a := range args {
		parts = append(parts, quoteWindowsArg(a))
	}
	cmdLine := strings.Join(parts, " ")
	// Windows PowerShell needs a typed Win32_ProcessStartup instance for
	// the embedded argument. A client-only CIM object can yield 0x80041005.
	return fmt.Sprintf(
		"$ErrorActionPreference = 'Stop'; $ProgressPreference = 'SilentlyContinue'; "+
			"$s = ([wmiclass]'Win32_ProcessStartup').CreateInstance(); $s.ShowWindow = [uint16]0; "+
			"$r = ([wmiclass]'Win32_Process').Create(%s, $null, $s); "+
			"if ($r.ReturnValue -ne 0) { [Console]::Error.WriteLine(\"Win32_Process.Create returned $($r.ReturnValue)\"); exit [int]$r.ReturnValue }; "+
			"Write-Output $r.ProcessId",
		psSingleQuote(cmdLine),
	)
}
