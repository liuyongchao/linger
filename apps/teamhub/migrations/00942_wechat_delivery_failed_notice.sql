-- +goose Up
ALTER TABLE messages DROP CONSTRAINT messages_room_notice_shape;
ALTER TABLE messages ADD CONSTRAINT messages_room_notice_shape CHECK (
    ((message_kind = 'room_notice'::text) = (notice IS NOT NULL))
    AND ((notice IS NULL) OR ((notice ->> 'type'::text) = ANY (ARRAY[
        'agent_created'::text,
        'member_added'::text,
        'agent_profile_changed'::text,
        'web_site_access'::text,
        'web_search_tip'::text,
        'web_local_search_updated'::text,
        'wechat_delivery_failed'::text
    ])))
);

-- +goose Down
ALTER TABLE messages DROP CONSTRAINT messages_room_notice_shape;
ALTER TABLE messages ADD CONSTRAINT messages_room_notice_shape CHECK (
    ((message_kind = 'room_notice'::text) = (notice IS NOT NULL))
    AND ((notice IS NULL) OR ((notice ->> 'type'::text) = ANY (ARRAY[
        'agent_created'::text,
        'member_added'::text,
        'agent_profile_changed'::text,
        'web_site_access'::text,
        'web_search_tip'::text,
        'web_local_search_updated'::text
    ])))
);
