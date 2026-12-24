package main

import (
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestBrowserComputeEndToEnd(t *testing.T) {
	if os.Getenv("PAN_TEST_BROWSER_SCAN") != "1" {
		t.Skip("opt-in Edge and Playwright integration test")
	}
	store, root := syntheticComputeStore(t)
	clip := filepath.Join(t.TempDir(), "clip.mp4")
	out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=640x360:rate=24", "-t", "18", "-c:v", "libx264", "-movflags", "+faststart", clip).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v", out, err)
	}
	data, err := os.ReadFile(clip)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b", "c"} {
		path := filepath.Join(root, id+".mp4")
		if err = os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		if err = UpsertFile(&FileRecord{UUID: id, Name: id + ".mp4", FullPath: path, ParentPath: root, Ext: "mp4", Size: int64(len(data))}); err != nil {
			t.Fatal(err)
		}
	}
	server := httptest.NewServer(InitAPI())
	defer server.Close()
	out, err = exec.Command("python", "-c", `
from playwright.sync_api import sync_playwright
import sys,time
with sync_playwright() as p:
 b=p.chromium.launch(channel='msedge')
 page=b.new_page()
 page.on('pageerror',lambda e: print(e,flush=True))
 page.goto(sys.argv[1]+'/videos/similar')
 page.get_by_role('button',name='用本浏览器扫描').click(timeout=10000)
 try:
  for attempt in range(90):
   status=page.request.get(sys.argv[1]+'/api/video-library/compute').json()['data']
   if status['state']=='done': break
   if status['state']=='failed': raise RuntimeError(status)
   page.wait_for_timeout(500)
  else: raise RuntimeError(status)
 finally:
  print(page.locator('body').inner_text(),flush=True)
`, server.URL).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v", out, err)
	}
	var pairs int
	if err = store.db.QueryRow("SELECT count(*) FROM compute_matches WHERE kind='same'").Scan(&pairs); err != nil || pairs != 3 {
		t.Fatalf("same pairs %d: %v %s", pairs, err, out)
	}
}
