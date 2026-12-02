-- A desktop endpoint belongs to the machine, independently of its current execution.
CREATE TRIGGER provision_desktop_vnc AFTER INSERT ON machines
WHEN EXISTS (SELECT 1 FROM templates WHERE id=NEW.template_id
    AND json_extract(spec_json,'$.boot_mode')='system'
    AND json_extract(spec_json,'$.desktop_profile') IN ('computer-use-v1','software-vnc-v1'))
BEGIN
    INSERT INTO services(id,machine_id,name,revision,kind,guest_port,readiness_json,access_json,enabled)
    VALUES ('svc_'||lower(hex(randomblob(16))),NEW.id,'desktop-vnc',1,'vnc',5900,'{"type":"tcp"}','{"private":true}',1);
END;

INSERT INTO services(id,machine_id,name,revision,kind,guest_port,readiness_json,access_json,enabled)
SELECT 'svc_'||lower(hex(randomblob(16))),m.id,
    CASE WHEN EXISTS (SELECT 1 FROM services WHERE machine_id=m.id AND name='desktop-vnc')
        THEN 'desktop-vnc-'||lower(hex(randomblob(8))) ELSE 'desktop-vnc' END,
    1,'vnc',5900,'{"type":"tcp"}','{"private":true}',1
FROM machines m JOIN templates t ON t.id=m.template_id
WHERE m.deleted_at IS NULL AND json_extract(t.spec_json,'$.boot_mode')='system'
    AND json_extract(t.spec_json,'$.desktop_profile') IN ('computer-use-v1','software-vnc-v1')
    AND NOT EXISTS (SELECT 1 FROM services WHERE machine_id=m.id AND kind='vnc'
        AND public_host IS NULL AND public_port IS NULL AND (guest_port=5900
            OR json_extract(t.spec_json,'$.desktop_profile')='software-vnc-v1'));
