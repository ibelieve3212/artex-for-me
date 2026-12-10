package server

import "testing"

// Windows 马的列目录走 forfiles 的 `@isdir @fsize @relpath` 输出。以前这里直接发
// `ls -la`，cmd.exe 报「不是内部或外部命令」，前端文件页整页 502。解析要稳到能处理
// 带空格/中文的文件名，并且把目录空转出的 forfiles 错误行自然丢掉。
func TestParseForfiles(t *testing.T) {
	out := "FALSE 1234 \".\\a.txt\"\r\n" +
		"TRUE <DIR> \".\\Program Files\"\r\n" +
		"FALSE 0 \".\\中文 文件.log\"\r\n" +
		"ERROR: No files found with the specified search criteria.\r\n"
	got := parseForfiles(out)
	if len(got) != 3 {
		t.Fatalf("应解析出 3 条，实际 %d: %+v", len(got), got)
	}
	if got[0].Name != "a.txt" || got[0].IsDir || got[0].Size != 1234 {
		t.Errorf("第 1 条应为文件 a.txt 1234B，实际 %+v", got[0])
	}
	if got[1].Name != "Program Files" || !got[1].IsDir {
		t.Errorf("第 2 条应为目录 Program Files（名字含空格），实际 %+v", got[1])
	}
	if got[2].Name != "中文 文件.log" || got[2].IsDir || got[2].Size != 0 {
		t.Errorf("第 3 条应为中文文件名，实际 %+v", got[2])
	}
	if empty := parseForfiles("ERROR: No files found\r\n"); len(empty) != 0 {
		t.Errorf("空目录应返回空列表，实际 %+v", empty)
	}
}
