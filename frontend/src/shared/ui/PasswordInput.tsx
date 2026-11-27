import { EyeInvisibleOutlined, EyeOutlined } from '@ant-design/icons'
import { Input, type InputProps, type InputRef } from 'antd'
import type { ComponentProps, Ref } from 'react'

function PasswordToggle({ onClick, ...props }: ComponentProps<'button'>) {
  return (
    <button
      {...props}
      type="button"
      onClick={(event) => {
        event.stopPropagation()
        onClick?.(event)
      }}
    />
  )
}

export function PasswordInput(props: InputProps & { ref?: Ref<InputRef> }) {
  return (
    <Input.Password
      {...props}
      iconRender={(visible) => (
        <PasswordToggle
          disabled={props.disabled}
          aria-label={visible ? 'Скрыть пароль' : 'Показать пароль'}
          aria-controls={props.id}
        >
          {visible ? (
            <EyeOutlined aria-hidden="true" />
          ) : (
            <EyeInvisibleOutlined aria-hidden="true" />
          )}
        </PasswordToggle>
      )}
    />
  )
}
