;; One reviewed import-free artifact. The Proplet checks the envelope.
;; The bounded reader uses the same bytes to fold watt-hours into hourly bins.
(component
  (core module $m
    (memory (export "memory") 1 1)
    (global $next (mut i32) (i32.const 64))
    (func (export "alloc") (param i32 i32 i32 i32) (result i32)
      global.get $next
      global.get $next local.get 3 i32.add global.set $next)
    (func (export "valid") (param i32 i32 i32 i32 i32 i32) (result i32)
      ;; UTC RFC3339 seconds, followed by the immutable definition UUID.
      local.get 1 i32.const 20 i32.eq
      local.get 3 i32.const 20 i32.eq i32.and
      local.get 5 i32.const 36 i32.eq i32.and
      local.get 0 i32.load8_u offset=19 i32.const 90 i32.eq i32.and
      local.get 2 i32.load8_u offset=19 i32.const 90 i32.eq i32.and)
    ;; Jan 2 08:05 recovery must see only energy received before 08:00.
    ;; Return zero for excluded readings. The meter accepts positive integer Wh.
    (func (export "credit") (param f64 f64 f64 f64 f64) (result f64)
      local.get 2 local.get 0 f64.ge
      local.get 2 local.get 1 f64.lt i32.and
      local.get 3 local.get 1 f64.lt i32.and
      (if (result f64) (then local.get 4) (else f64.const 0)))
    (func (export "add") (param f64 f64) (result f64)
      local.get 0 local.get 1 f64.add))
  (core instance $i (instantiate $m))
  (func (export "valid") (param "start" string) (param "end" string)
    (param "definition" string) (result bool)
    (canon lift (core func $i "valid") (memory $i "memory") (realloc (func $i "alloc"))))
  (func (export "credit") (param "start" f64) (param "end" f64)
    (param "measured" f64) (param "arrived" f64) (param "wh" f64) (result f64)
    (canon lift (core func $i "credit")))
  (func (export "add") (param "total" f64) (param "wh" f64) (result f64)
    (canon lift (core func $i "add"))))
