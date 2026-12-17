package utils

import (
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRemoteFileName(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		remotePath string
		windows    bool
		want       string
		wantErr    string
	}{
		{name: "absolute file", remotePath: "/etc/app.conf", want: "app.conf"},
		{name: "relative file", remotePath: "logs/app.log", want: "app.log"},
		{name: "empty path", remotePath: "", wantErr: "file name"},
		{name: "current directory basename", remotePath: "/tmp/.", wantErr: "file name"},
		{name: "parent directory basename", remotePath: "/tmp/..", wantErr: "file name"},
		{name: "trailing slash", remotePath: "/tmp/app.conf/", wantErr: "file name"},
		{name: "backslash basename", remotePath: `/tmp/..\saved`, wantErr: "file name"},
		{name: "linux name holding a windows path", remotePath: `C:\Users\alice\report.txt`, wantErr: "file name"},
		{name: "windows drive backslash path", remotePath: `C:\Users\alice\report.txt`, windows: true, want: "report.txt"},
		{name: "windows drive forward slash path", remotePath: "C:/Users/alice/report.txt", windows: true, want: "report.txt"},
		{name: "windows unc path", remotePath: `\\fileserver\share\docs\report.txt`, windows: true, want: "report.txt"},
		{name: "windows empty path", remotePath: "", windows: true, wantErr: "file name"},
		{name: "windows current directory basename", remotePath: `C:\Users\.`, windows: true, wantErr: "file name"},
		{name: "windows parent directory basename", remotePath: `C:\Users\..`, windows: true, wantErr: "file name"},
		{name: "windows bare parent directory", remotePath: "..", windows: true, wantErr: "file name"},
		{name: "windows trailing backslash", remotePath: `C:\Users\alice\`, windows: true, wantErr: "file name"},
		{name: "windows drive root", remotePath: `C:\`, windows: true, wantErr: "file name"},
		{name: "windows bare drive", remotePath: "C:", windows: true, wantErr: "file name"},
		{name: "windows drive relative path in wire form", remotePath: "/C:report.txt", windows: true, wantErr: "drive"},
		{name: "windows drive relative path behind a backslash", remotePath: `\C:report.txt`, windows: true, wantErr: "drive"},
		{name: "windows drive path in wire form", remotePath: "/C:/report.txt", windows: true, want: "report.txt"},
		{name: "windows unc share root", remotePath: `\\fileserver\share`, windows: true, wantErr: "file name"},
		{name: "windows drive relative path", remotePath: "C:report.txt", windows: true, wantErr: "drive's root"},
		{name: "windows relative path", remotePath: `Documents\report.txt`, windows: true, want: "report.txt"},
		{name: "windows bare name", remotePath: "report.txt", windows: true, want: "report.txt"},
		{name: "windows rooted path without a drive", remotePath: `\opt\run.sh`, windows: true, want: "run.sh"},
		{name: "windows home path", remotePath: `~\Documents\report.txt`, windows: true, want: "report.txt"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := RemoteFileName(tt.remotePath, tt.windows)

			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.Equal(t, tt.wantErr != "file name", IsUsageError(err), "only a drive-relative refusal is a usage error: %v", err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestWindowsPathFromRoot(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		remotePath string
		want       bool
	}{
		{name: "drive backslash root", remotePath: `C:\Users\alice\report.txt`, want: true},
		{name: "drive forward slash root", remotePath: "C:/Users/alice/report.txt", want: true},
		{name: "unc share", remotePath: `\\fileserver\share\report.txt`, want: false},
		{name: "wire form drive", remotePath: "/C:/Users/alice/report.txt", want: true},
		{name: "wire form drive relative", remotePath: "/C:report.txt"},
		{name: "drive behind a backslash", remotePath: `\C:\Users\report.txt`, want: true},
		{name: "drive relative behind a backslash", remotePath: `\C:report.txt`},
		{name: "drive relative", remotePath: "C:report.txt"},
		{name: "rooted without a drive", remotePath: `\report.txt`},
		{name: "relative", remotePath: `Documents\report.txt`},
		{name: "home", remotePath: `~\report.txt`},
		{name: "empty", remotePath: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := WindowsPathFromRoot(tt.remotePath)

			assert.Equal(t, tt.want, got)
		})
	}
}

func TestWindowsWirePath(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		remotePath string
		want       string
	}{
		{name: "drive backslash path", remotePath: `C:\Users\alice\report.txt`, want: "/C:/Users/alice/report.txt"},
		{name: "drive forward slash path", remotePath: "C:/Users/alice/", want: "/C:/Users/alice/"},
		{name: "bare drive", remotePath: "C:", want: "/C:"},
		{name: "wire form unchanged", remotePath: "/C:/Users/alice/", want: "/C:/Users/alice/"},
		{name: "home path", remotePath: `~\Documents\`, want: "~/Documents/"},
		{name: "rooted path without a drive", remotePath: `\opt\run.ps1`, want: "/opt/run.ps1"},
		{name: "unc path", remotePath: `\\fileserver\share\docs`, want: "//fileserver/share/docs"},
		{name: "empty path", remotePath: "", want: ""},
		{name: "directory named like the home", remotePath: `.\~\report.txt`, want: "./~/report.txt"},
		{name: "unc root alone", remotePath: "//", want: "//"},
		{name: "parent element kept", remotePath: `~\..\shared\`, want: "~/../shared/"},
		{name: "root alone", remotePath: `\`, want: "/"},
		{name: "relative path", remotePath: `Documents\report.txt`, want: "Documents/report.txt"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := WindowsWirePath(tt.remotePath)

			assert.Equal(t, tt.want, got)
		})
	}
}

func TestRemotePathBase(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		remotePath string
		windows    bool
		want       string
		unixOnly   bool // a Windows client splits a backslash and a drive in any name
	}{
		{name: "linux path", remotePath: "/home/alice/report.txt", want: "report.txt"},
		{name: "linux trailing slash", remotePath: "/home/alice/logs/", want: "logs"},
		{name: "linux file name holding a backslash", remotePath: `/home/alice/a\b.txt`, want: `a\b.txt`, unixOnly: true},
		{name: "linux file name with a drive-like colon", remotePath: "a:notes.txt", want: "a:notes.txt", unixOnly: true},
		{name: "windows drive backslash path", remotePath: `C:\Users\alice\report.txt`, windows: true, want: "report.txt"},
		{name: "windows drive forward slash path", remotePath: "C:/Users/alice/report.txt", windows: true, want: "report.txt"},
		{name: "windows drive mixed separators", remotePath: `C:/Users\alice/report.txt`, windows: true, want: "report.txt"},
		{name: "windows drive trailing backslash", remotePath: `C:\Users\alice\logs\`, windows: true, want: "logs"},
		{name: "windows drive relative path", remotePath: "C:report.txt", windows: true, want: "report.txt"},
		{name: "windows wire form drive path", remotePath: "/C:/logs/", windows: true, want: "logs"},
		{name: "windows wire form drive root", remotePath: "/C:/", windows: true, want: "/"},
		{name: "windows relative path", remotePath: `Documents\report.txt`, windows: true, want: "report.txt"},
		{name: "windows drive root", remotePath: `C:\`, windows: true, want: "/"},
		{name: "windows rooted path without a drive", remotePath: `\Users\alice\report.txt`, windows: true, want: "report.txt"},
		{name: "windows unc path", remotePath: `\\fileserver\share\docs\report.txt`, windows: true, want: "report.txt"},
		{name: "windows unc share root", remotePath: `\\fileserver\share`, windows: true, want: "."},
		{name: "windows unc forward slash after share", remotePath: `\\fileserver\share/docs/report.txt`, windows: true, want: "report.txt"},
		{name: "windows unc forward slashes", remotePath: "//fileserver/share/report.txt", windows: true, want: "report.txt"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if tt.unixOnly && runtime.GOOS == "windows" {
				t.Skip("a Windows client cannot keep a backslash or a drive in a file name")
			}

			got := RemotePathBase(tt.remotePath, tt.windows)

			assert.Equal(t, tt.want, got)
		})
	}
}

func TestRemotePathDir(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		remotePath string
		windows    bool
		want       string
	}{
		{name: "linux path", remotePath: "/home/alice/report.txt", want: "/home/alice"},
		{name: "windows wire form drive path", remotePath: "/C:/Users/alice/report.txt", windows: true, want: `C:\Users\alice`},
		{name: "linux bare name", remotePath: "report.txt", want: "."},
		{name: "linux name holding backslashes", remotePath: `C:\Users\alice\report.txt`, want: "."},
		{name: "windows drive backslash path", remotePath: `C:\Users\alice\report.txt`, windows: true, want: `C:\Users\alice`},
		{name: "windows drive forward slash path", remotePath: "C:/Users/alice/report.txt", windows: true, want: `C:\Users\alice`},
		{name: "windows drive root file", remotePath: `C:\report.txt`, windows: true, want: `C:\`},
		{name: "windows rooted path without a drive", remotePath: `\Users\alice\report.txt`, windows: true, want: `\Users\alice`},
		{name: "windows relative path", remotePath: `Documents\report.txt`, windows: true, want: "Documents"},
		{name: "windows unc path", remotePath: `\\fileserver\share\docs\report.txt`, windows: true, want: `\\fileserver\share\docs`},
		{name: "windows unc forward slash after share", remotePath: `\\fileserver\share/docs/report.txt`, windows: true, want: `\\fileserver\share\docs`},
		{name: "windows unc share root", remotePath: `\\fileserver\share`, windows: true, want: `\\fileserver\share\`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := RemotePathDir(tt.remotePath, tt.windows)

			assert.Equal(t, tt.want, got)
		})
	}
}

func TestRefuseWindowsDriveRelativeLeavesAUNCRootToTheServer(t *testing.T) {
	t.Parallel()
	for _, remotePath := range []string{`\\`, "//", `\\\`} {
		assert.NoError(t, RefuseWindowsDriveRelative(remotePath), remotePath)
	}
}

func TestWithAccountNamesTheAccountWhereTheRemotePathNeedsIt(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, target, account, want string
	}{
		{name: "home", target: "my-server:~/app.log", account: "alice", want: "alice@my-server:~/app.log"},
		{name: "windows home", target: `my-server:~\app.log`, account: "alice", want: `alice@my-server:~\app.log`},
		{name: "absolute", target: "my-server:/var/app.log", account: "alice", want: "my-server:/var/app.log"},
		{name: "no account", target: "my-server:~/app.log", want: "my-server:~/app.log"},
		{name: "account with at sign", target: "my-server:~/app.log", account: "alice@example.com", want: "my-server:~/app.log"},
		{name: "one letter server", target: "h:/var/app.log", account: "alice", want: "alice@h:/var/app.log"},
		{name: "one letter server and no account", target: "h:/var/app.log", want: "h:/var/app.log"},
		{name: "one letter server and an account with at sign", target: "h:/var/app.log", account: "alice@example.com", want: "h:/var/app.log"},
		{name: "windows local account", target: "h:/var/app.log", account: `.\alice`, want: "h:/var/app.log"},
		{name: "windows local account at home", target: "my-server:~/app.log", account: `.\alice`, want: "my-server:~/app.log"},
		{name: "windows domain account", target: "my-server:~/app.log", account: `CORP\alice`, want: `CORP\alice@my-server:~/app.log`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, WithAccount(tt.target, tt.account))
		})
	}
}
