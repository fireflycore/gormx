package logger

import (
	"path"
	"strconv"
	"strings"
)

// normalizeIgnoreFiles 复制并统一来源规则的路径分隔符，跳过不指向文件的空规则。
// 结果只由 logger 持有且不再修改，LogMode 返回的副本可以安全共享。
func normalizeIgnoreFiles(files []string) []string {
	rules := make([]string, 0, len(files))
	for _, file := range files {
		file = path.Clean(strings.ReplaceAll(strings.TrimSpace(file), `\`, "/"))
		if file != "." && file != "/" {
			rules = append(rules, file)
		}
	}
	return rules
}

// ignoresFile 匹配 SQL 日志中的直接来源位置，不扫描调用栈或解析运行工作目录。
// 目录后缀必须从完整路径段开始，避免 data/file.go 误匹配 metadata/file.go。
func (l *logger) ignoresFile(source string) bool {
	if len(l.ignoreFiles) == 0 || source == "" {
		return false
	}
	// 只去掉日志位置末尾的行号，保留 Windows 盘符中的冒号。
	if colon := strings.LastIndexByte(source, ':'); colon >= 0 {
		if _, err := strconv.Atoi(source[colon+1:]); err == nil {
			source = source[:colon]
		}
	}
	source = path.Clean(strings.ReplaceAll(source, `\`, "/"))
	for _, rule := range l.ignoreFiles {
		if source == rule || strings.HasSuffix(source, "/"+rule) {
			return true
		}
	}
	return false
}
