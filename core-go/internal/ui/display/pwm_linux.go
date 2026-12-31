//go:build linux

package display

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
)

const (
	defaultPWMChipDir = "/sys/class/pwm/pwmchip0"
	defaultPWMChan    = "3"
)

type PWMBacklight struct {
	mu      sync.Mutex
	pwmDir  string
	maxPct  int
	period  int
	current int
}

func NewPWMBacklight(maxPct int) *PWMBacklight {
	if maxPct <= 0 || maxPct > 100 {
		maxPct = 95
	}
	p := &PWMBacklight{
		pwmDir:  defaultPWMChipDir + "/pwm" + defaultPWMChan,
		maxPct:  maxPct,
		period:  100000,
		current: 50,
	}
	p.probeInitial()
	return p
}

func (p *PWMBacklight) probeInitial() {
	if _, err := os.Stat(p.pwmDir); err != nil {
		// Try exporting channel if pwmchip0 exists.
		_ = os.WriteFile(defaultPWMChipDir+"/export", []byte(defaultPWMChan), 0o644)
	}
	if b, err := os.ReadFile(p.pwmDir + "/period"); err == nil {
		if v, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && v > 0 {
			p.period = v
		} else {
			p.period = 100000
			_ = os.WriteFile(p.pwmDir+"/period", []byte(strconv.Itoa(p.period)), 0o644)
		}
	}
	if b, err := os.ReadFile(p.pwmDir + "/duty_cycle"); err == nil && p.period > 0 {
		if d, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && d >= 0 {
			pct := (d * 100) / p.period
			if pct > 0 && pct <= 100 {
				p.current = pct
			}
		}
	}
	if b, err := os.ReadFile(p.pwmDir + "/enable"); err == nil {
		if strings.TrimSpace(string(b)) != "1" && p.current > 0 {
			_ = p.Set(p.current)
		}
	}
}

func (p *PWMBacklight) Set(percent int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if percent < 0 {
		percent = 0
	}
	if percent > p.maxPct {
		percent = p.maxPct
	}
	p.current = percent
	if _, err := os.Stat(p.pwmDir); err != nil {
		return nil // non-fatal on hosts without sysfs pwm
	}
	if p.period <= 0 {
		p.period = 100000
		_ = os.WriteFile(p.pwmDir+"/period", []byte(strconv.Itoa(p.period)), 0o644)
	}
	duty := (p.period * percent) / 100
	if err := os.WriteFile(p.pwmDir+"/duty_cycle", []byte(strconv.Itoa(duty)), 0o644); err != nil {
		return fmt.Errorf("write pwm duty_cycle: %w", err)
	}
	enableVal := "1"
	if percent == 0 {
		enableVal = "0"
	}
	_ = os.WriteFile(p.pwmDir+"/enable", []byte(enableVal), 0o644)
	return nil
}

func (p *PWMBacklight) Get() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.current
}
