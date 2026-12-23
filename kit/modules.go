package iapkit

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
)

// ErrModuleOff는 그 기능의 선택 모듈이 DB에 깔리지 않았다는 뜻이다. Migrate에 WithModules로 켠다(spec.md 6.1).
var ErrModuleOff = errors.New("iapkit: 선택 모듈이 깔리지 않았다(Migrate에 WithModules로 켠다)")

// 모듈이 깔렸는지는 그 모듈의 대표 테이블이 있는지로 본다. 기록(iapkit_schema_history)을 보지 않는 이유:
// Java판 · 다른 서버가 깐 DB, 손으로 SQL을 적용한 DB도 같은 답을 내게
var moduleTable = map[Module]string{
	ModuleLedger:      "iap_journal",
	ModuleEvents:      "iap_events",
	ModuleWebPayments: "iap_payments",
}

// moduleOn은 모듈이 깔렸는지다. 깔린 것만 기억한다(모듈은 지우지 않으므로). 깔리지 않았으면 매번 다시 묻는다:
// 서버가 켜진 채로 다른 서버가 Migrate로 모듈을 켜면 그다음 호출부터 보인다
func (s *Kit) moduleOn(ctx context.Context, m Module) (bool, error) {
	if _, ok := s.modOn.Load(m); ok {
		return true, nil
	}
	table, ok := moduleTable[m]
	if !ok {
		return false, fmt.Errorf("iapkit: unknown module %q", m)
	}
	var on bool
	if err := s.DB.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, table).Scan(&on); err != nil {
		return false, err
	}
	if on {
		s.modOn.Store(m, true)
	}
	return on, nil
}

// needs는 모듈이 있어야 하는 HTTP 경로를 감싼다. 없으면 404 iap_module_off(경로가 없는 것과 같게 본다).
func (s *Kit) needs(m Module, h handler) handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		on, err := s.moduleOn(r.Context(), m)
		if err != nil {
			return err
		}
		if !on {
			if !s.adminOK(r) {
				return notFound // 운영자가 아니면 모듈이 있는지도 알리지 않는다(지금 쓰는 경로는 모두 운영자용)
			}
			return apiError{404, "iap_module_off", fmt.Sprintf("선택 모듈 %s가 깔리지 않았다", m)}
		}
		return h(w, r)
	}
}

// moduleOffOnce는 정기 처리가 "모듈이 없어 건너뜀"을 모듈마다 한 번만 남기게 한다.
func (s *Kit) moduleOffOnce(m Module, why string) {
	if _, loaded := s.modOffLogged.LoadOrStore(m, true); !loaded {
		log.Printf("iap module %s not installed: %s skipped (Migrate with WithModules to enable)", m, why)
	}
}
