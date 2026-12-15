package live

import "testing"

func TestWindowAudioApps(t *testing.T) {
	window := Source{PID: 300, Name: "Rex"}
	const rootID = "application:200:134408381239876543"
	for _, tt := range []struct {
		name    string
		parent  string
		created uint64
		session bool
		want    string
	}{
		{"silent app with sibling renderer", `C:\Rex.exe`, 134408381239876543, false, rootID},
		{"existing session uses same root", `C:\REX.exe`, 134408381239876543, true, rootID},
		{"unrelated launcher", `D:\Rex.exe`, 1, false, "application:300:134408381239876544"},
		{"reused parent PID", `C:\Rex.exe`, 134408381239876545, false, "application:300:134408381239876544"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			apps := []AudioApp{{PID: 100, ID: "application:100:1", Name: "rustdesk.exe"}}
			if tt.session {
				apps = append(apps, AudioApp{PID: 200, ID: rootID, Name: "rex.exe", Active: true})
			}
			got := windowAudioApps(window, apps, map[uint32]uint32{300: 200, 200: 100}, func(pid uint32) (string, uint64) {
				switch pid {
				case 300:
					return `C:\Rex.exe`, 134408381239876544
				case 200:
					return tt.parent, tt.created
				default:
					return `C:\rustdesk.exe`, 1
				}
			})
			if len(got) != 2 || got[0].Recommended || !got[1].Recommended || got[1].ID != tt.want || got[1].Active != tt.session {
				t.Fatalf("want only %s, got %+v", tt.want, got)
			}
		})
	}
}
