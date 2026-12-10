package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/Autumn-27/artex/db"
)

const (
	maxTaskNameRunes           = 200
	maxTaskMetadataRequestSize = 16 << 10
)

// updateTaskMetadata changes list-only task metadata. It intentionally does not
// touch lifecycle state, scheduling, or the task's immutable description/goal.
func (s *Server) updateTaskMetadata(w http.ResponseWriter, r *http.Request) {
	taskID := r.PathValue("id")
	if _, ok := s.m.Task(taskID); !ok {
		writeErr(w, http.StatusNotFound, "task not found")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxTaskMetadataRequestSize)
	var request struct {
		Name   *string `json:"name"`
		Pinned *bool   `json:"pinned"`
		// EndlessRun 三态无休止运行：true/false 直接落库，null 表示「清空回跟随全局」。
		// 用 RawMessage 是为了区分「字段没出现」（不动）和「字段是 null」（清空）——
		// 一个 *bool 做不到，两者都会是 nil。
		EndlessRun json.RawMessage `json:"endless_run"`
	}
	if err := decode(r, &request); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeErr(w, http.StatusRequestEntityTooLarge, "请求正文过大")
		} else {
			writeErr(w, http.StatusBadRequest, err.Error())
		}
		return
	}
	if request.Name == nil && request.Pinned == nil && len(request.EndlessRun) == 0 {
		writeErr(w, http.StatusBadRequest, "至少需要提供 name、pinned 或 endless_run")
		return
	}
	if request.Name != nil {
		name := strings.TrimSpace(*request.Name)
		if name == "" {
			writeErr(w, http.StatusBadRequest, "任务名称不能为空")
			return
		}
		if utf8.RuneCountInString(name) > maxTaskNameRunes {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("任务名称最多 %d 个字符", maxTaskNameRunes))
			return
		}
		request.Name = &name
	}
	patch := db.TaskPatch{Name: request.Name, Pinned: request.Pinned}
	if len(request.EndlessRun) > 0 {
		if string(request.EndlessRun) == "null" {
			patch.ClearEndlessRun = true
		} else {
			var v bool
			if err := json.Unmarshal(request.EndlessRun, &v); err != nil {
				writeErr(w, http.StatusBadRequest, "endless_run 必须是 true、false 或 null")
				return
			}
			patch.EndlessRun = &v
		}
	}
	task, err := s.m.UpdateTaskMetadata(taskID, patch)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if task == nil {
		writeErr(w, http.StatusNotFound, "task not found")
		return
	}
	writeJSON(w, http.StatusOK, taskDTO(task, s.resolvedTaskStatus(task)))
}
