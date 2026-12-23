// Package migrations는 결제 테이블의 마이그레이션 파일이다. Go판(kit)과 Java판이 이 한 벌을 함께 쓴다.
// 앱은 직접 읽지 않고 kit의 Migrate를 부른다.
package migrations

import "embed"

//go:embed *.sql modules.txt
var FS embed.FS
