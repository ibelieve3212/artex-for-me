//go:build embedui

package main

// embedsWebUI 告诉 doctor 这个二进制是否内嵌了前端（由 -tags embedui 决定）。
const embedsWebUI = true
