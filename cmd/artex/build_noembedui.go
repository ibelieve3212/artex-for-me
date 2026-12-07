//go:build !embedui

package main

// embedsWebUI：默认构建不内嵌前端（开发态），doctor 会提示这一点。
const embedsWebUI = false
