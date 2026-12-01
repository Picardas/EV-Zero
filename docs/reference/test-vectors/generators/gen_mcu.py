# Regenerates mcu-frames.json: python3 -I gen_mcu.py ../mcu-frames.json
import json,sys,math
def ck(s): return '%02X'%(sum(s.encode())&0xFF)
def req(payload): f='+'+payload; return f+ck(f)+'\r'
FMT='%02X%01X%03X%03X%03X%03X%03X%03X%03X%02X%01X%01X%03X%04X%04X%04X%02X%01X%01X%02X%03X%08X%03X%03X%03X%03X%03X%01X'
def mock_reply(duty_req, plug=1, fault=0, poll_no=1, charge_no=0, maxd=0x215):
    duty=min(duty_req,maxd)
    if fault: state,relay,cur,flt=4,0,0,1; duty=0
    elif plug and duty>=100:
        state,relay,flt=0x0c,1,0; cur=min(int((duty*0.06)*10.0),312)
    elif plug: state,relay,cur,flt=0x0a,0,0,0
    else: state,relay,cur,flt=6,0,0,0
    p=FMT%(0x14,0xF,0x200,duty,0x100,0x354,5,cur,50,state,relay,plug,duty,0,poll_no,charge_no,flt,1,1,0xA5,maxd,0x12345678,0,0x3C,cur,0,0,0)
    assert len(p)==76
    f='!'+p; return f+ck(f)
def validate(r):  # start '!' or '?', checksum over start..payload
    i=min([k for k in (r.find('!'),r.find('?')) if k>=0])
    body,c=r[i:-2],r[-2:]
    assert ck(body)==c, (body,c); return body[1:]
F=[(0,2,'firmware_version'),(2,1,'current_switch_setting'),(3,3,'control_pilot_voltage*'),(6,3,'charge_duty'),(9,3,'plug_present_voltage*'),(12,3,'live_voltage_raw'),(15,3,'neutral_voltage*'),(18,3,'daylight_detection*'),(21,3,'mains_frequency'),(24,2,'charger_state'),(26,1,'relay_state'),(27,1,'plug_state'),(28,3,'hub_duty_limit'),(31,4,'charge_duty_timer*'),(35,4,'station_uptime*'),(39,4,'charge_time*'),(43,2,'state_of_mains*'),(45,1,'cp_line_state*'),(46,1,'station_ID*'),(47,2,'random_value*'),(49,3,'max_current_raw'),(52,8,'persistent_id'),(60,3,'watchdog_current_raw'),(63,3,'watchdog_time_raw'),(66,3,'p1_current_x10'),(69,3,'p2_current_x10'),(72,3,'p3_current_x10'),(75,1,'eco_7_switch')]
def decode(p,corr=77.8):
    d={n:int(p[o:o+w],16) for o,w,n in F if o+w<=len(p)}
    v=d['live_voltage_raw']*(1/(2*math.sqrt(2)))*corr/100; i=d.get('p1_current_x10',0)/10
    d['_derived']={'voltage_V':round(v,3),'current_A':i,'power_W':round(v*i,3),'hub_duty_limit_A':round(d['hub_duty_limit']*0.06,3),'max_current_A':round(d['max_current_raw']*0.06,3)}
    return d
V={'checksum':'sum of all ASCII bytes before the 2 checksum digits (INCLUDING the leading + / ! / ?) & 0xFF, as %02X uppercase; CR (0x0D) terminates every frame',
   'requests':[], 'replies':[]}
V['requests'].append({'name':'discover','payload':'1','wire':req('1'),'wire_hex':req('1').encode().hex()})
ADDR='0000ABCD'  # placeholder board address (real addresses are private)
for addr in (ADDR,'MOCK0001'):
  for duty in (0,0x064,0x10B,0x215):
    w=req('0'+addr+'%03X'%duty); V['requests'].append({'name':'poll','addr':addr,'duty':duty,'amps':round(duty*0.06,2),'wire':w,'wire_hex':w.encode().hex()})
live='?'+ADDR+ck('?'+ADDR)
V['replies'].append({'name':'discover reply (real-board format, placeholder address)','wire_without_cr':live,'payload':validate(live),'note':'board address = payload'})
for name,kw in [('mock idle-plugged duty 0',dict(duty_req=0)),('mock charging duty 0x215',dict(duty_req=0x215,poll_no=2,charge_no=1)),('mock unplugged (synthetic: mock branch not reachable at runtime)',dict(duty_req=0,plug=0,poll_no=3)),('mock mains fault (synthetic: mock branch not reachable at runtime)',dict(duty_req=0x215,fault=1,poll_no=4))]:
    r=mock_reply(**kw); p=validate(r)
    V['replies'].append({'name':name,'request_duty':kw['duty_req'],'wire_without_cr':r,'length_with_cr':len(r)+1,'decoded':decode(p)})
V['field_names_note']='* = field name from OpenEO; unused by EV-Zero. Offsets are into the payload (after the start char). The mock replies are synthetic records in the live board\'s 76-character format (the counters at offsets 35/39 depend on poll history).'
V['negative']=[{'wire':'?'+ADDR+ck(ADDR),'expect':'reject: bad checksum (checksum computed without the leading ?)'},{'wire':'?'+ADDR.lower()+ck('?'+ADDR),'expect':'reject: checksum mismatch (lowercase changes sum)'},{'wire':'garbage'+live,'expect':'accept: validator scans forward to the first valid start char'}]
json.dump(V,open(sys.argv[1],'w'),indent=1)
for r in V['replies']: print(r['name'], r['wire_without_cr'])
for q in V['requests'][:5]: print(q['wire'].strip())
