package main

import (
	"github.com/jimjibone/log"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/core"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/installer"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/internal/auth"
	"github.com/jimjibone/woodhouse-core/shared/random"
)

const (
	installerNotificationSource   = "client-update"
	installerNotificationCategory = "clients"
)

// installerNotifier raises the installer's notices as admin notifications.
type installerNotifier struct {
	manager *core.NotificationManager
}

func (n installerNotifier) Notify(notice installer.Notice) {
	level := core.InfoLevel
	switch notice.Level {
	case installer.NoticeSuccess:
		level = core.SuccessLevel
	case installer.NoticeWarning:
		level = core.WarningLevel
	case installer.NoticeError:
		level = core.ErrorLevel
	}
	id, err := random.GenerateRandomString(10)
	if err != nil {
		log.Errorf("installer: failed to generate notification id: %s", err)
		return
	}
	notification := core.NewNotification(id, notice.Title, notice.Body, level, core.AudienceRole(auth.AdminRole))
	notification.Source = installerNotificationSource
	notification.Category = installerNotificationCategory
	notification.CollapseKey = notice.CollapseKey
	notification.Link = notice.Link
	if err := n.manager.Add(notification); err != nil {
		log.Errorf("installer: failed to add notification %s: %s", notification, err)
	}
}
