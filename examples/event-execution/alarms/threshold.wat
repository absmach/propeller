;; Copyright (c) Abstract Machines
;; SPDX-License-Identifier: Apache-2.0

(component
  (core module $rule
    (func (export "evaluate") (param $reading f64) (param $limit f64) (result i32)
      ;; A numeric fault from a sensor is still telemetry. Exercise an
      ;; actual Wasmtime evaluation failure for an impossible temperature.
      (if (f64.lt (local.get $reading) (f64.const -273.15))
        (then unreachable))
      (f64.gt (local.get $reading) (local.get $limit))))
  (core instance $instance (instantiate $rule))
  (func (export "evaluate") (param "reading" f64) (param "limit" f64) (result bool)
    (canon lift (core func $instance "evaluate"))))
